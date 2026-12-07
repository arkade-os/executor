// Package execution runs the loop that keeps the coins and the attempts it dispatches.
package execution

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	delegationapp "github.com/arkade-os/executor/internal/core/application/delegation"
	registryapp "github.com/arkade-os/executor/internal/core/application/registry"
	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/internal/core/domain/execution"
	"github.com/arkade-os/executor/internal/core/domain/registry"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/arkade-os/executor/pkg/template"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/wire/v2"
	log "github.com/sirupsen/logrus"
)

const (
	pageSize    = 1000
	stopMargin  = 10 * time.Second // on top of a session's duration, what Stop waits for the batch in flight
	maxListings = 8
	// arkd stamps a vtxo's update with its own clock, read when the write began.
	reconcileOverlap = 10 * time.Minute
)

var (
	errNotSelected = errors.New("not selected by a batch within the intent timeout")
	errNotLanded   = errors.New("its batch did not spend the coins")
)

var never = time.Unix(1<<40, 0)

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
	info             ports.ArkInfo
	nextDue          time.Time // the next coin to become ready, zero when none will
	dispatched       time.Time
	sub              ports.Subscription
	chainSub         ports.ChainSubscription
	tip              delegation.Tip
	inflight         map[string]string // the status each script is being listed for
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
	started          time.Time

	attemptsSucceeded, attemptsFailed uint64 // since the daemon started
	templateFailures                  uint64 // failures charged to a template

	reconciling, reconcileAgain bool // a reconnect during a full reconcile queues one more
	reconciledAsOf              time.Time
}

// pending is an attempt the loop follows until it lands or fails.
type pending struct {
	attempt delegation.Attempt
	busy    bool              // a worker is talking to arkd about it
	spent   map[string]string // its stored coins seen spent, by what spent them
	landBy  time.Time
}

type reconnected struct{}

type reconcileDone struct {
	began    time.Time
	answered bool
}

type reconciled struct {
	vtxos    map[string][]ports.Output
	complete bool
}

// unspents is what the chain lists at a script whose status hash became status.
type unspents struct {
	script, status string
	utxos          []ports.Output
}

type tick struct{}

// attemptUpdate is a state a worker persisted.
type attemptUpdate struct{ attempt delegation.Attempt }

// attemptDone says arkd finalized the attempt: it waits for its coins to be seen spent.
type attemptDone struct{ attempt delegation.Attempt }

type attemptLost struct{ attempt delegation.Attempt }

// attemptFailed carries a worker's failure.
type attemptFailed struct {
	attempt delegation.Attempt // ID is zero when nothing was persisted yet
	err     error
	retryIn time.Duration // the coins are ready again after this long
}

// skipped releases coins no attempt can spend for now; delegation is the one whose queued entry
// goes, if any.
type skipped struct {
	coins      []string
	delegation int64
}

// intentReady says every coin of an intent delegation is ready for a batch.
type intentReady struct{ coins []delegation.Coin }

// selected says batches took these delegations' intents.
type selected struct{ delegations []int64 }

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
		slots:    make(chan struct{}, limits.OffchainConcurrency),
		pending:  map[int64]*pending{},
		entries:  map[int64]execution.Entry{},
		inflight: map[string]string{},
		listing:  make(chan struct{}, maxListings),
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
	s.started = time.Now()
	info, err := s.ark.Info(ctx)
	if err != nil {
		return fmt.Errorf("arkd info: %w", err)
	}
	s.info = info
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
	if err := s.rehome(stranded); err != nil {
		return err
	}
	attempts, err := s.attempts.ListPending(ctx)
	if err != nil {
		return err
	}
	for _, a := range attempts {
		s.rebroadcast(a)
		if err := s.await(s.track(a)); err != nil {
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
	for _, p := range s.pending {
		if !p.landBy.IsZero() {
			s.settle(p, now)
		}
	}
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
		log.WithFields(log.Fields{"txid": ev.Txid, "outputs": len(ev.Outputs)}).
			Debug("script event")
		s.update(scriptsOf(ev.Outputs), now, func(w delegation.Watched) []delegation.Coin {
			return syncVtxos(w, ev.Outputs, false, s.ownerOf(w, now, delegation.Attempt{}))
		})
	case ports.ChainEvent:
		s.chainEvent(ev, now)
	case unspents:
		s.reconcileOnchain(ev, now)
	case reconnected:
		log.Info("script subscription reconnected")
		if s.reconciling {
			s.reconcileAgain = true
		} else {
			s.reconcileAll()
		}
	case reconcileDone:
		log.Info("reconcile done")
		s.reconciling = false
		if ev.answered {
			s.reconciledAsOf = ev.began
		}
		if s.reconcileAgain {
			s.reconcileAgain = false
			s.reconcileAll()
		}
	case reconciled:
		s.update(
			slices.Collect(maps.Keys(ev.vtxos)),
			now,
			func(w delegation.Watched) []delegation.Coin {
				return syncVtxos(
					w, ev.vtxos[w.Script], ev.complete, s.ownerOf(w, now, delegation.Attempt{}),
				)
			},
		)
	case delegation.Delegation:
		s.follow(ev, now)
	case tick:
		for _, p := range s.pending {
			if !p.landBy.IsZero() && !p.landBy.After(now) {
				s.settle(p, now)
			}
		}
	case attemptUpdate:
		s.track(ev.attempt)
	case attemptDone:
		p := s.track(ev.attempt)
		p.busy = false
		s.settle(p, now)
	case attemptLost:
		p := s.track(ev.attempt)
		p.busy, p.landBy = false, now.Add(s.limits.LandingWindow)
		s.settle(p, now)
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
	for {
		ready, err := s.coins.Ready(s.ctx, now, s.tip, pageSize)
		if err == nil {
			err = s.coins.Hold(s.ctx, outpointsOf(slices.Concat(ready...)))
		}
		if err != nil {
			if s.ctx.Err() == nil {
				log.WithError(err).Error("dispatch ready coins")
			}
			break
		}
		for _, coins := range ready {
			s.wg.Go(func() { s.spendOffchain(coins) })
		}
		if len(ready) < pageSize {
			break
		}
	}
	reserved, _ := s.counts()
	if entries := s.plan(now).
		Registrations(now, max(s.session.MaxIntents-reserved, 0)); len(
		entries,
	) > 0 {
		for i := range entries {
			entries[i].Reserved = true
			s.entries[entries[i].DelegationID] = entries[i]
		}
		s.batch.register(entries)
	}
	plan := s.plan(now)
	next, err := s.coins.NextReady(s.ctx, now, s.tip)
	if err != nil && s.ctx.Err() == nil {
		log.WithError(err).Error("next ready coin")
	}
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

func (s *Service) track(a delegation.Attempt) *pending {
	p, ok := s.pending[a.ID]
	if !ok {
		p = &pending{busy: true, spent: map[string]string{}}
		s.pending[a.ID] = p
	}
	p.attempt = a
	return p
}

func (s *Service) failed(ev attemptFailed, now time.Time) {
	a := ev.attempt
	fields := log.Fields{"delegation": a.DelegationID, "txid": strings.Join(a.Spenders(), ",")}
	err := a.Fail(ev.err)
	if err == nil {
		err = s.attempts.AddOrUpdate(s.ctx, &a)
	}
	if err != nil && s.ctx.Err() == nil {
		log.WithError(err).WithFields(fields).Error("record failed attempt")
	}
	delete(s.pending, a.ID)
	s.attemptsFailed++
	if chargesTemplate(ev.err) {
		s.record(a.DelegationID, ev.err)
	}
	s.dequeue(a.DelegationID)
	if rotates(ev.err) {
		if err := s.coins.Backoff(
			s.ctx, a.DelegationID, a.Coins, now.Add(s.limits.RetryDelay),
		); err != nil && s.ctx.Err() == nil {
			log.WithError(err).WithField("delegation", a.DelegationID).Error("backoff tuple")
		}
		s.release(a.Coins, now)
		s.yield(a, now)
	} else {
		s.release(a.Coins, now.Add(ev.retryIn))
	}
	log.WithError(ev.err).WithFields(fields).Warn("attempt failed")
}

func (s *Service) succeed(p *pending) {
	a := p.attempt
	fields := log.Fields{"delegation": a.DelegationID, "txid": strings.Join(a.Spenders(), ",")}
	if err := a.Succeeded(); err != nil {
		log.WithError(err).WithFields(fields).Error("land attempt")
		return
	}
	if err := s.attempts.AddOrUpdate(s.ctx, &a); err != nil && s.ctx.Err() == nil {
		log.WithError(err).WithFields(fields).Error("record succeeded attempt")
	}
	delete(s.pending, a.ID)
	s.attemptsSucceeded++
	s.record(a.DelegationID, nil)
	s.release(a.Coins, time.Time{})
	log.WithFields(fields).Info("attempt succeeded")
}

func (s *Service) record(delegationID int64, failure error) {
	d, err := s.delegations.GetDelegation(s.ctx, delegationID)
	if failure != nil {
		s.templateFailures++
	}
	if err == nil {
		var failures int
		var status string
		if failures, status, err = s.templates.RecordOutcome(
			s.ctx, d.TemplateID, failure == nil, s.limits.TemplateMaxFailures,
		); err == nil &&
			status == registry.TemplateStatusDisabled &&
			failures == s.limits.TemplateMaxFailures {
			log.WithFields(log.Fields{"template": d.TemplateID, "failures": failures}).
				Warn("template disabled by its failures")
		}
	}
	if err != nil && s.ctx.Err() == nil {
		log.WithError(err).WithField("delegation", delegationID).Error("record template outcome")
	}
}

func (s *Service) landing(c delegation.Coin, now time.Time) {
	for _, p := range s.pending {
		if slices.Contains(p.attempt.Coins, c.Outpoint) {
			p.spent[c.Outpoint] = c.SpentBy
			s.settle(p, now)
		}
	}
}

func (s *Service) settle(p *pending, now time.Time) {
	if conflict := s.attribute(p); conflict != "" {
		s.failed(attemptFailed{
			attempt: p.attempt,
			err:     fmt.Errorf("coin %s spent by another transaction", conflict),
			retryIn: s.retryIn(p.attempt, false),
		}, now)
		return
	}
	spenders := p.attempt.Spenders()
	for outpoint, by := range p.spent {
		if by == "" {
			continue
		}
		if len(spenders) > 0 && !slices.Contains(spenders, by) {
			s.failed(attemptFailed{
				attempt: p.attempt, err: fmt.Errorf("coin %s spent by %s", outpoint, by),
				retryIn: s.retryIn(p.attempt, false),
			}, now)
			return
		}
	}
	s.nameOnchainSpends(p)
	if by, kind := observedSpend(p); kind == spendConflict {
		s.failed(attemptFailed{
			attempt: p.attempt, err: errors.New("coins spent by different transactions"),
			retryIn: s.retryIn(p.attempt, false),
		}, now)
		return
	} else if kind == spendAgreed && len(spenders) == 0 && !p.busy {
		_, batched := p.attempt.Proof()
		p.attempt.AddTx(delegation.Tx{Txid: by, Onchain: batched, Spends: true})
		spenders = p.attempt.Spenders()
	}
	matched := 0
	for _, op := range p.attempt.Coins {
		if by := p.spent[op]; by != "" && slices.Contains(spenders, by) {
			matched++
		}
	}
	switch {
	case !p.busy && len(p.attempt.Coins) > 0 && matched == len(p.attempt.Coins):
		s.succeed(p)
	case !p.landBy.IsZero() && !now.Before(p.landBy):
		if s.confirmedSpend(p) {
			s.succeed(p)
			return
		}
		s.failed(attemptFailed{
			attempt: p.attempt, err: errNotLanded, retryIn: s.retryIn(p.attempt, true),
		}, now)
	}
}

const (
	spendIncomplete = iota
	spendAgreed
	spendConflict
)

func (s *Service) nameOnchainSpends(p *pending) {
	if s.chain == nil || s.coins == nil || p.busy || len(p.attempt.Spenders()) > 0 {
		return
	}
	var missing []string
	for _, op := range p.attempt.Coins {
		if by, seen := p.spent[op]; seen && by == "" {
			missing = append(missing, op)
		}
	}
	if len(missing) == 0 {
		return
	}
	coins, err := s.coins.ListByDelegation(s.ctx, p.attempt.DelegationID)
	if err != nil {
		return
	}
	byOutpoint := make(map[string]delegation.Coin, len(coins))
	for _, c := range coins {
		byOutpoint[c.Outpoint] = c
	}
	for _, op := range missing {
		c, ok := byOutpoint[op]
		if !ok || !c.Onchain || c.Script == "" {
			continue
		}
		txid, err := s.chain.Spender(s.ctx, c.Script, op)
		if err != nil || txid == "" {
			continue
		}
		p.spent[op] = txid
	}
}

func observedSpend(p *pending) (string, int) {
	if len(p.attempt.Coins) == 0 {
		return "", spendIncomplete
	}
	var agreed string
	for _, op := range p.attempt.Coins {
		by := p.spent[op]
		if by == "" {
			return "", spendIncomplete
		}
		if agreed == "" {
			agreed = by
			continue
		}
		if by != agreed {
			return "", spendConflict
		}
	}
	return agreed, spendAgreed
}

func (s *Service) confirmedSpend(p *pending) bool {
	if s.attribute(p) != "" {
		return false
	}
	spenders := p.attempt.Spenders()
	if len(spenders) == 0 || len(p.spent) != len(p.attempt.Coins) {
		return false
	}
	for _, op := range p.attempt.Coins {
		if !slices.Contains(spenders, p.spent[op]) {
			return false
		}
	}
	return true
}

func (s *Service) attribute(p *pending) string {
	empty := false
	for _, by := range p.spent {
		if by == "" {
			empty = true
			break
		}
	}
	if !empty {
		return ""
	}
	spenders := p.attempt.Spenders()
	if len(spenders) != 1 {
		return ""
	}
	tx, err := s.chain.Transaction(s.ctx, spenders[0])
	if err != nil || tx == nil {
		return ""
	}
	ins := map[string]bool{}
	for _, in := range tx.TxIn {
		ins[in.PreviousOutPoint.String()] = true
	}
	for _, op := range p.attempt.Coins {
		by, seen := p.spent[op]
		if !seen || by != "" {
			continue
		}
		if ins[op] {
			p.spent[op] = spenders[0]
			continue
		}
		return op
	}
	return ""
}

func (s *Service) rebroadcast(a delegation.Attempt) {
	for _, tx := range a.Txs {
		if !tx.Onchain || !tx.Spends || len(tx.Raw) == 0 {
			continue
		}
		msg := &wire.MsgTx{}
		if err := msg.Deserialize(bytes.NewReader(tx.Raw)); err != nil || !witnessTx(msg) {
			continue
		}
		if _, err := s.chain.Broadcast(s.ctx, msg); err != nil && s.ctx.Err() == nil {
			log.WithError(err).WithField("txid", tx.Txid).Warn("rebroadcast")
		}
	}
}

func witnessTx(tx *wire.MsgTx) bool {
	for _, in := range tx.TxIn {
		if len(in.Witness) > 0 {
			return true
		}
	}
	return false
}

// retryIn is how long the coins of a pending attempt wait: a batched attempt waits for the next
// session unless a batch, not the coins, is at fault.
func (s *Service) retryIn(a delegation.Attempt, again bool) time.Duration {
	switch _, batched := a.Proof(); {
	case !batched:
		return s.limits.RetryDelay
	case again:
		return 0
	}
	return s.session.Duration
}

// await has the attempt of a previous run wait for the stored coins to show where theirs went.
func (s *Service) await(p *pending) error {
	coins, err := s.coins.ListByDelegation(s.ctx, p.attempt.DelegationID)
	if err != nil {
		return err
	}
	for _, c := range coins {
		if c.Status == delegation.Spent && slices.Contains(p.attempt.Coins, c.Outpoint) {
			p.spent[c.Outpoint] = c.SpentBy
		}
	}
	p.busy, p.landBy = false, s.started.Add(s.limits.LandingWindow)
	return nil
}

// follow watches or forgets the scripts of a changed delegation and gives their coins to their
// owners.
func (s *Service) follow(d delegation.Delegation, now time.Time) {
	active := d.Status == delegation.StatusActive
	if active {
		if err := s.coins.ClearDelegationBackoff(s.ctx, d.ID); err != nil && s.ctx.Err() == nil {
			log.WithError(err).WithField("id", d.ID).Error("clear delegation backoff")
		}
	}
	if !active {
		s.withdraw(d.ID)
	}
	watched, err := s.moveScripts(inputScripts(d.Inputs), now, delegation.Attempt{})
	if err != nil {
		if s.ctx.Err() == nil {
			log.WithError(err).WithField("id", d.ID).Error("follow delegation")
		}
		return
	}
	claimed := map[string]delegation.Watched{}
	for _, w := range watched {
		claimed[scriptKey(w.Script, w.Onchain)] = w
	}
	var arkAdd, arkRemove, chainAdd, chainRemove []string
	seen := map[string]bool{}
	for _, in := range d.Inputs {
		if in.Script == "" {
			continue
		}
		key := scriptKey(in.Script, in.Onchain)
		if seen[key] {
			continue
		}
		seen[key] = true
		add, remove := &arkAdd, &arkRemove
		if in.Onchain {
			add, remove = &chainAdd, &chainRemove
		}
		w, ok := claimed[key]
		switch {
		case !active && !ok:
			*remove = append(*remove, in.Script)
		case active && ok && !slices.ContainsFunc(w.Claims, func(c delegation.Claim) bool {
			return c.DelegationID != d.ID
		}):
			*add = append(*add, in.Script)
		}
	}
	slices.Sort(arkAdd)
	slices.Sort(arkRemove)
	slices.Sort(chainAdd)
	slices.Sort(chainRemove)
	if len(arkAdd)+len(arkRemove)+len(chainAdd)+len(chainRemove) == 0 {
		return
	}
	log.WithFields(log.Fields{"id": d.ID, "status": d.Status, "add": len(arkAdd) + len(chainAdd), "remove": len(arkRemove) + len(chainRemove)}).
		Debug("delegation changed")
	if len(arkAdd)+len(arkRemove) > 0 {
		if err := s.sub.Update(s.ctx, arkAdd, arkRemove); err != nil && s.ctx.Err() == nil {
			log.WithError(err).Error("update the script subscription")
		}
	}
	if len(arkAdd) > 0 {
		s.wg.Go(func() { s.reconcile(arkAdd, time.Time{}) })
	}
	if len(chainAdd)+len(chainRemove) > 0 {
		if err := s.chainSub.Update(
			s.ctx, chainAdd, chainRemove,
		); err != nil &&
			s.ctx.Err() == nil {
			log.WithError(err).Error("update the chain subscription")
		}
	}
}

func (s *Service) rehome(scripts []string) error {
	if len(scripts) == 0 {
		return nil
	}
	_, err := s.moveScripts(scripts, time.Now(), delegation.Attempt{})
	return err
}

func (s *Service) yield(a delegation.Attempt, now time.Time) {
	d, err := s.delegations.GetDelegation(s.ctx, a.DelegationID)
	if err == nil {
		_, err = s.moveScripts(inputScripts(d.Inputs), now, a)
	}
	if err != nil && s.ctx.Err() == nil {
		log.WithError(err).WithField("delegation", a.DelegationID).Error("yield coins")
	}
}

func (s *Service) moveScripts(
	scripts []string, now time.Time, failed delegation.Attempt,
) ([]delegation.Watched, error) {
	watched, err := s.coins.Watched(s.ctx, scripts)
	if err != nil {
		return nil, err
	}
	return watched, s.move(watched, now, failed)
}

func (s *Service) move(
	watched []delegation.Watched, now time.Time, failed delegation.Attempt,
) error {
	var moved []delegation.Coin
	for _, w := range watched {
		owner := s.ownerOf(w, now, failed)
		for _, c := range w.Coins {
			o := owner(c)
			if o.DelegationID == c.DelegationID && o.Input == c.Input {
				continue
			}
			c = heldBy(c, o)
			c.Due = s.due(c, now)
			moved = append(moved, c)
		}
	}
	if err := s.coins.Upsert(s.ctx, moved...); err != nil {
		return err
	}
	for _, c := range moved {
		log.WithFields(log.Fields{
			"outpoint": c.Outpoint, "delegation": c.DelegationID, "due": c.Due,
		}).Debug("coin moved")
	}
	return nil
}

func (s *Service) ownerOf(
	w delegation.Watched, now time.Time, failed delegation.Attempt,
) func(delegation.Coin) delegation.Claim {
	var instances map[delegation.Claim]*delegationapp.Instance
	return func(c delegation.Coin) delegation.Claim {
		if len(w.Claims) == 1 {
			return w.Claims[0]
		}
		if instances == nil {
			instances = s.instances(w.Claims)
		}
		return w.Owner(func(cl delegation.Claim) (time.Time, bool) {
			inst := instances[cl]
			if inst == nil {
				return never, false
			}
			due := dueAt(inst.Template, heldBy(c, cl), now)
			if retry := now.Add(s.limits.RetryDelay); cl.DelegationID == failed.DelegationID &&
				slices.Contains(failed.Coins, c.Outpoint) && retry.After(due) {
				due = retry
			}
			spendable := s.tip.Final(cl.Locktime) &&
				s.tip.Final(arklib.AbsoluteLocktime(cl.TxLocktime))
			return due, spendable
		})
	}
}

func (s *Service) instances(
	claims []delegation.Claim,
) map[delegation.Claim]*delegationapp.Instance {
	instances := make(map[delegation.Claim]*delegationapp.Instance, len(claims))
	for _, cl := range claims {
		if inst, err := s.delegations.Instance(s.ctx, cl.DelegationID); err == nil &&
			!inst.Disabled {
			instances[cl] = inst
		}
	}
	return instances
}

// chainEvent applies a new tip to the onchain coins, or has the script listed when its status is
// not the stored one.
func (s *Service) chainEvent(ev ports.ChainEvent, now time.Time) {
	if ev.Tip != nil {
		s.tip = *ev.Tip
		coins, err := s.coins.Onchain(s.ctx)
		if err != nil {
			if s.ctx.Err() == nil {
				log.WithError(err).Error("list onchain coins")
			}
			return
		}
		var changes []delegation.Coin
		for _, c := range coins {
			if next, changed := refresh(c, c.Height, s.tip, now); changed {
				changes = append(changes, next)
			}
		}
		s.persist(changes, now)
		return
	}
	known, watched, err := s.coins.ScriptStatus(s.ctx, ev.Script)
	if err != nil {
		if s.ctx.Err() == nil {
			log.WithError(err).WithField("script", ev.Script).Error("read script status")
		}
		return
	}
	if !watched || known == ev.Status {
		return
	}
	s.inflight[ev.Script] = ev.Status
	s.wg.Go(func() { s.list(ev.Script, ev.Status) })
}

func (s *Service) list(script, status string) {
	select {
	case s.listing <- struct{}{}:
		defer func() { <-s.listing }()
	case <-s.ctx.Done():
		return
	}
	utxos, err := s.chain.Unspents(s.ctx, script)
	if err != nil {
		if s.ctx.Err() == nil {
			log.WithError(err).WithField("script", script).Error("list unspents")
		}
		return
	}
	s.send(unspents{script: script, status: status, utxos: utxos})
}

// reconcileOnchain applies a listing unless a newer status was seen since it was asked for.
func (s *Service) reconcileOnchain(ev unspents, now time.Time) {
	if want, ok := s.inflight[ev.script]; !ok || want != ev.status {
		return
	}
	delete(s.inflight, ev.script)
	if !s.update([]string{ev.script}, now, func(w delegation.Watched) []delegation.Coin {
		return syncUtxos(w, ev.utxos, s.tip, now, s.ownerOf(w, now, delegation.Attempt{}))
	}) {
		return
	}
	if err := s.coins.SetScriptStatus(
		s.ctx, ev.script, ev.status,
	); err != nil &&
		s.ctx.Err() == nil {
		log.WithError(err).Error("store script status")
	}
}

func (s *Service) reconcileAll() {
	s.reconciling = true
	var since time.Time
	if !s.reconciledAsOf.IsZero() {
		since = s.reconciledAsOf.Add(-reconcileOverlap)
	}
	s.wg.Go(func() {
		began := time.Now()
		s.send(reconcileDone{began: began, answered: s.reconcile(nil, since)})
	})
}

func (s *Service) reconcile(scripts []string, since time.Time) bool {
	if scripts == nil {
		var err error
		if scripts, err = s.coins.Scripts(s.ctx, false); err != nil {
			if s.ctx.Err() == nil {
				log.WithError(err).Error("list scripts to reconcile")
			}
			return false
		}
	}
	vtxos := 0
	for start := 0; start < len(scripts); start += ports.MaxScripts {
		chunk := scripts[start:min(start+ports.MaxScripts, len(scripts))]
		found, err := s.indexer.Vtxos(s.ctx, chunk, since)
		if err != nil {
			if s.ctx.Err() == nil {
				log.WithError(err).Error("reconcile coins")
			}
			return false
		}
		result := reconciled{vtxos: map[string][]ports.Output{}, complete: since.IsZero()}
		if result.complete {
			for _, script := range chunk {
				result.vtxos[script] = nil
			}
		}
		for _, v := range found {
			result.vtxos[v.Script] = append(result.vtxos[v.Script], v)
		}
		vtxos += len(found)
		if len(result.vtxos) > 0 {
			s.send(result)
		}
	}
	log.WithFields(log.Fields{"scripts": len(scripts), "vtxos": vtxos}).Info("coins reconciled")
	return true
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

// update applies f to those of scripts the active delegations claim and stores what it changed;
// false when none is claimed or they could not be read.
func (s *Service) update(
	scripts []string, now time.Time, f func(delegation.Watched) []delegation.Coin,
) bool {
	watched, err := s.coins.Watched(s.ctx, scripts)
	if err != nil {
		if s.ctx.Err() == nil {
			log.WithError(err).Error("read watched scripts")
		}
		return false
	}
	var changes []delegation.Coin
	for _, w := range watched {
		changes = append(changes, f(w)...)
	}
	s.persist(changes, now)
	return len(watched) > 0
}

func (s *Service) release(outpoints []string, retry time.Time) {
	if err := s.coins.Release(s.ctx, outpoints, retry); err != nil && s.ctx.Err() == nil {
		log.WithError(err).Error("release coins")
	}
}

func (s *Service) persist(changes []delegation.Coin, now time.Time) {
	for i, c := range changes {
		if c.Status == delegation.Present && c.Due.IsZero() {
			changes[i].Due = s.due(c, now)
		}
		if c.Onchain && c.Height > 0 && c.ConfirmedMTP.IsZero() && c.Status == delegation.Present {
			mtp, err := s.chain.MedianTime(s.ctx, c.Height-1)
			if err == nil {
				changes[i].ConfirmedMTP = mtp
			}
		}
	}
	// stored before anything lands on them, so a succeeded attempt never shows a present coin
	if err := s.coins.Upsert(s.ctx, changes...); err != nil && s.ctx.Err() == nil {
		log.WithError(err).Error("store coins")
	}
	for _, c := range changes {
		fields := log.Fields{"outpoint": c.Outpoint, "delegation": c.DelegationID}
		if c.Status != delegation.Spent {
			log.WithFields(fields).WithField("due", c.Due).Debug("coin stored")
			continue
		}
		log.WithFields(fields).WithField("spent_by", c.SpentBy).Debug("coin spent")
		if err := s.coins.ClearBackoff(s.ctx, c.Outpoint); err != nil && s.ctx.Err() == nil {
			log.WithError(err).WithField("outpoint", c.Outpoint).Error("clear tuple backoff")
		}
		s.withdraw(c.DelegationID, c.Outpoint)
		s.landing(c, now)
	}
}

// due asks the delegation's template instance; a failure makes the coin due now and is logged.
func (s *Service) due(c delegation.Coin, now time.Time) time.Time {
	inst, err := s.delegations.Instance(s.ctx, c.DelegationID)
	if err != nil {
		log.WithError(err).WithField("delegation", c.DelegationID).Error("instantiate template")
		return now
	}
	return dueAt(inst.Template, c, now)
}

func dueAt(inst *template.Instance, c delegation.Coin, now time.Time) time.Time {
	src := &template.Source{
		Amount: c.Amount, Expiry: c.ExpiresAt, CreatedAt: c.CreatedAt, Confirms: c.Confirmations,
	}
	if op, err := wire.NewOutPointFromString(c.Outpoint); err == nil {
		src.Outpoint = *op
	}
	return inst.DueAt(c.Input, src, now)
}

func inputScripts(inputs []delegation.Input) []string {
	var scripts []string
	for _, in := range inputs {
		if in.Script != "" && !slices.Contains(scripts, in.Script) {
			scripts = append(scripts, in.Script)
		}
	}
	slices.Sort(scripts)
	return scripts
}

func scriptsOf(outputs []ports.Output) []string {
	var out []string
	for _, o := range outputs {
		if !slices.Contains(out, o.Script) {
			out = append(out, o.Script)
		}
	}
	return out
}

func scriptKey(script string, onchain bool) string {
	if onchain {
		return script + ":1"
	}
	return script + ":0"
}

func outpointsOf(coins []delegation.Coin) []string {
	out := make([]string, 0, len(coins))
	for _, c := range coins {
		out = append(out, c.Outpoint)
	}
	return out
}
