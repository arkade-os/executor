// Package execution runs the loop that keeps the coins and the attempts it dispatches.
package execution

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	delegationapp "github.com/arkade-os/executor/internal/core/application/delegation"
	registryapp "github.com/arkade-os/executor/internal/core/application/registry"
	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/internal/core/domain/execution"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/btcsuite/btcd/btcec/v2"
	log "github.com/sirupsen/logrus"
)

const (
	pageSize   = 1000
	stopMargin = 10 * time.Second
)

var errNotSelected = errors.New("not selected by a batch within the intent timeout")

type Limits struct {
	OffchainConcurrency int
	AttemptTimeout      time.Duration // building and signing an offchain attempt
	RetryDelay          time.Duration // before the coins of a failed attempt are ready again
	IntentsPerBatch     int           // intents arkd takes per batch
	IntentTimeout       time.Duration // an intent not selected by then is forgotten and queued again
	MinBatchExpiry      time.Duration
	Reserve             time.Duration // before expiry, the latest a coin enters a batch
	BanDuration         time.Duration // the coins of an intent a batch failed on keep out of the queue
	LandingWindow       time.Duration // after a restart or the loss of the batch events, how long a batched attempt waits to see its coins spent
	TemplateMaxFailures int           // consecutive failed attempts that disable a template
	LoopStall           time.Duration // how long the loop may stay silent past a due time before it is unhealthy
}

type Service struct {
	delegations      *delegationapp.Service
	templates        *registryapp.Service
	ark              ports.Signer
	indexer          ports.Indexer
	chain            ports.ChainWatcher
	emulator         ports.Emulator
	batchCosignerKey *btcec.PrivateKey // signs arkd's vtxo tree
	batchCosigner    string            // its public key, as arkd names tree cosigners
	coins            delegation.CoinRepository
	attempts         delegation.AttemptRepository
	summaries        ports.SummaryRepository
	limits           Limits
	nextDue          time.Time // the next coin to become ready, zero when none will
	dispatched       time.Time
	sub              ports.Subscription
	chainSub         ports.ChainSubscription
	tip              delegation.Tip
	listingFor       map[string]string
	listing          chan struct{}
	events           chan any
	ctx              context.Context
	stop             context.CancelFunc
	done             chan struct{}
	wg               sync.WaitGroup
	slots            chan struct{} // the offchain worker pool
	timer            *time.Timer
	pending          map[int64]*pending
	entries          map[int64]execution.Entry // queued by delegation, touched by the loop only
	session          execution.Session
	batch            *batchWorker
	status           atomic.Pointer[Status]
	beat             atomic.Int64 // when the loop last handled something, unix nanoseconds
	wake             atomic.Int64 // when its timer is set to fire, zero when unset

	attemptsSucceeded, attemptsFailed uint64 // since the daemon started
	templateFailures                  uint64 // failures charged to a template

	reconciling, reconcileAgain bool // a reconnect during a full reconcile queues one more
	reconciledAsOf              time.Time
}

type tick struct{}

// skipped releases coins no attempt can spend for now; delegation is the one whose queued entry
// goes, if any.
type skipped struct {
	coins      []string
	delegation int64
}

func NewService(
	delegations *delegationapp.Service, templates *registryapp.Service, ark ports.Signer,
	indexer ports.Indexer, chain ports.ChainWatcher, emulator ports.Emulator, key *btcec.PrivateKey,
	coins delegation.CoinRepository, attempts delegation.AttemptRepository,
	summaries ports.SummaryRepository, limits Limits,
) *Service {
	s := &Service{
		delegations: delegations, templates: templates, ark: ark, indexer: indexer, chain: chain,
		emulator: emulator, batchCosignerKey: key, coins: coins, attempts: attempts,
		summaries: summaries, limits: limits, events: make(chan any, 256),
		slots:      make(chan struct{}, limits.OffchainConcurrency),
		pending:    map[int64]*pending{},
		entries:    map[int64]execution.Entry{},
		listingFor: map[string]string{},
		listing:    make(chan struct{}, maxListings),
	}
	if key != nil {
		s.batchCosigner = hex.EncodeToString(key.PubKey().SerializeCompressed())
	}
	s.batch = newBatchWorker(s)
	return s
}

func (s *Service) Start(ctx context.Context) error {
	s.ctx, s.stop = context.WithCancel(ctx)
	s.done = make(chan struct{})
	landBy := time.Now().Add(s.limits.LandingWindow)
	info, err := s.ark.Info(ctx)
	if err != nil {
		return fmt.Errorf("arkd info: %w", err)
	}
	s.session = execution.Session{
		Duration: info.SessionDuration, MaxIntents: s.limits.IntentsPerBatch,
	}
	if s.tip, err = s.chain.Tip(ctx); err != nil {
		return fmt.Errorf("chain tip: %w", err)
	}
	if err := s.coins.ResetHolds(ctx); err != nil {
		return err
	}
	stranded, err := s.coins.Stranded(ctx)
	if err != nil {
		return err
	}
	if len(stranded) > 0 {
		if _, err := s.moveScripts(stranded, time.Now(), delegation.Attempt{}); err != nil {
			return err
		}
	}
	attempts, err := s.attempts.ListPending(ctx)
	if err != nil {
		return err
	}
	for _, a := range attempts {
		s.rebroadcast(a)
		if err := s.await(s.track(a), landBy); err != nil {
			return err
		}
	}
	scripts, err := s.coins.Scripts(ctx, false)
	if err != nil {
		return err
	}
	onchain, err := s.coins.Scripts(ctx, true)
	if err != nil {
		return err
	}
	if s.sub, err = s.indexer.Subscribe(s.ctx, scripts); err != nil {
		return err
	}
	if s.chainSub, err = s.chain.Subscribe(s.ctx, onchain); err != nil {
		s.sub.Stop()
		return fmt.Errorf("chain subscribe: %w", err)
	}
	events, stopEvents, err := s.ark.BatchEvents(s.ctx)
	if err != nil {
		s.sub.Stop()
		s.chainSub.Stop()
		return fmt.Errorf("batch events: %w", err)
	}
	log.WithFields(log.Fields{"scripts": len(scripts), "onchain": len(onchain), "pending": len(attempts)}).
		Info("coins loaded")
	s.delegations.OnChange(func(d delegation.Delegation) { s.send(d) })
	s.wg.Go(s.forward)
	s.wg.Go(func() { s.batch.run(events, stopEvents) })
	s.reconcileAll()
	s.timer = time.NewTimer(time.Hour)
	s.timer.Stop()
	go s.run()
	return nil
}

func (s *Service) Stop() {
	if s.stop == nil {
		return
	}
	s.batch.quiesce(s.session.Duration + stopMargin)
	s.stop()
	s.sub.Stop()
	s.chainSub.Stop()
	<-s.done
}

func (s *Service) Coins(ctx context.Context, delegationID int64) ([]delegation.Coin, error) {
	return s.coins.ListByDelegation(ctx, delegationID)
}

func (s *Service) Summaries(ctx context.Context, f ports.SummaryFilter) ([]ports.Summary, error) {
	return s.summaries.List(ctx, f)
}

func (s *Service) Spawned(ctx context.Context) (map[int64]ports.Spawned, error) {
	return s.summaries.Spawned(ctx)
}

func (s *Service) Attempts(
	ctx context.Context, delegationID, cursor int64, limit int,
) ([]delegation.Attempt, error) {
	return s.attempts.ListByDelegation(ctx, delegationID, cursor, limit)
}

func (s *Service) run() {
	defer close(s.done)
	defer s.wg.Wait()
	now := time.Now()
	s.settleRestored(now)
	s.beat.Store(now.UnixNano())
	s.dispatch(now)
	s.publish(now)
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.timer.C:
			s.handle(tick{}, time.Now())
		case ev := <-s.events:
			s.handle(ev, time.Now())
		}
	}
}

func (s *Service) handle(ev any, now time.Time) {
	s.beat.Store(now.UnixNano())
	switch ev := ev.(type) {
	case ports.ScriptEvent:
		s.scriptEvent(ev, now)
	case ports.ChainEvent:
		if ev.Tip != nil {
			s.newTip(*ev.Tip, now)
		} else {
			s.scriptChanged(ev)
		}
	case unspents:
		s.reconcileOnchain(ev, now)
	case reconnected:
		s.resubscribed()
	case reconcileDone:
		s.reconcileEnded(ev)
	case reconciled:
		s.reconcileOffchain(ev, now)
	case delegation.Delegation:
		s.follow(ev, now)
	case tick:
		s.settleOverdue(now)
	case attemptUpdate:
		s.track(ev.attempt)
	case attemptDone:
		s.workerDone(ev.attempt, now)
	case attemptLost:
		s.workerLost(ev.attempt, now)
	case attemptFailed:
		s.failed(ev, now)
	case skipped:
		s.dequeue(ev.delegation)
		s.release(ev.coins, now.Add(s.limits.RetryDelay))
	case intentReady:
		s.enqueue(ev)
	case selected:
		for _, id := range ev.delegations {
			s.dequeue(id)
		}
	}
	// a burst of events dispatches once, at its end or every second
	if len(s.events) == 0 || now.Sub(s.dispatched) >= time.Second {
		s.dispatch(now)
	}
	if len(s.events) == 0 {
		s.publish(now)
	}
}

func (s *Service) dispatch(now time.Time) {
	s.dispatched = now
	s.spendReady(now)
	s.registerDue(now)
	s.arm(now)
}

func (s *Service) spendReady(now time.Time) {
	for {
		ready, err := s.coins.Ready(s.ctx, now, s.tip, pageSize)
		if err == nil {
			err = s.coins.Hold(s.ctx, outpointsOf(slices.Concat(ready...)))
		}
		s.logFailure(err, "dispatch ready coins", nil)
		if err != nil {
			break
		}
		for _, coins := range ready {
			s.wg.Go(func() { s.spend(coins) })
		}
		if len(ready) < pageSize {
			break
		}
	}
}

func (s *Service) arm(now time.Time) {
	plan := s.plan(now)
	next, err := s.coins.NextReady(s.ctx, now, s.tip)
	s.logFailure(err, "next ready coin", nil)
	s.nextDue = next
	earlier := func(at time.Time) {
		if !at.IsZero() && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	if at, err := s.coins.NextBackoff(s.ctx, now); err != nil && s.ctx.Err() == nil {
		log.WithError(err).Error("next tuple backoff")
	} else {
		earlier(at)
	}
	earlier(plan.NextRegistration(now))
	for _, p := range s.pending {
		earlier(p.landBy)
	}
	s.timer.Stop()
	s.wake.Store(0)
	if !next.IsZero() {
		s.timer.Reset(max(next.Sub(now), 0))
		s.wake.Store(next.UnixNano())
	}
}

func (s *Service) forward() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case ev, ok := <-s.sub.Events():
			if !ok {
				return
			}
			s.send(ev)
		case ev, ok := <-s.chainSub.Events():
			if !ok {
				return
			}
			s.send(ev)
		case <-s.sub.Reconnects():
			s.send(reconnected{})
		}
	}
}

func (s *Service) send(ev any) {
	select {
	case s.events <- ev:
	case <-s.ctx.Done():
	}
}

func (s *Service) release(outpoints []string, retry time.Time) {
	err := s.coins.Release(s.ctx, outpoints, retry)
	s.logFailure(err, "release coins", nil)
}

func (s *Service) logFailure(err error, msg string, fields log.Fields) {
	if err != nil && s.ctx.Err() == nil {
		log.WithError(err).WithFields(fields).Error(msg)
	}
}

func outpointsOf(coins []delegation.Coin) []string {
	out := make([]string, 0, len(coins))
	for _, c := range coins {
		out = append(out, c.Outpoint)
	}
	return out
}
