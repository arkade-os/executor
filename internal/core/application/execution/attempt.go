package execution

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/btcsuite/btcd/wire/v2"
	log "github.com/sirupsen/logrus"
)

var (
	errNotLanded  = errors.New("its batch did not spend the coins")
	errSpentApart = errors.New("coins spent by different transactions")
)

type pending struct {
	attempt delegation.Attempt
	busy    bool
	spent   map[string]string
	landBy  time.Time
}

type attemptUpdate struct{ attempt delegation.Attempt }

type attemptDone struct{ attempt delegation.Attempt }

type attemptLost struct{ attempt delegation.Attempt }

type attemptFailed struct {
	attempt delegation.Attempt
	err     error
	retryIn time.Duration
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

func (s *Service) await(p *pending, landBy time.Time) error {
	coins, err := s.coins.ListByDelegation(s.ctx, p.attempt.DelegationID)
	if err != nil {
		return err
	}
	for _, c := range coins {
		if c.Status == delegation.Spent && slices.Contains(p.attempt.Coins, c.Outpoint) {
			p.spent[c.Outpoint] = c.SpentBy
		}
	}
	p.busy, p.landBy = false, landBy
	return nil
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

func (s *Service) settleRestored(now time.Time) {
	for _, p := range s.pending {
		if !p.landBy.IsZero() {
			s.settle(p, now)
		}
	}
}

func (s *Service) settleOverdue(now time.Time) {
	for _, p := range s.pending {
		if !p.landBy.IsZero() && !p.landBy.After(now) {
			s.settle(p, now)
		}
	}
}

func (s *Service) workerDone(a delegation.Attempt, now time.Time) {
	p := s.track(a)
	p.busy = false
	s.settle(p, now)
}

func (s *Service) workerLost(a delegation.Attempt, now time.Time) {
	p := s.track(a)
	p.busy, p.landBy = false, now.Add(s.limits.LandingWindow)
	s.settle(p, now)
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
	conflict := func(err error) {
		s.failed(attemptFailed{
			attempt: p.attempt, err: err, retryIn: s.retryIn(p.attempt, false),
		}, now)
	}
	if op := s.attribute(p); op != "" {
		conflict(fmt.Errorf("coin %s spent by another transaction", op))
		return
	}
	spenders := p.attempt.Spenders()
	for outpoint, by := range p.spent {
		if by != "" && len(spenders) > 0 && !slices.Contains(spenders, by) {
			conflict(fmt.Errorf("coin %s spent by %s", outpoint, by))
			return
		}
	}
	s.nameOnchainSpends(p)
	by, err := observedSpend(p)
	if err != nil {
		conflict(err)
		return
	}
	if by != "" && len(spenders) == 0 && !p.busy {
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

func (s *Service) nameOnchainSpends(p *pending) {
	if p.busy || len(p.attempt.Spenders()) > 0 {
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

func (s *Service) failed(ev attemptFailed, now time.Time) {
	a := ev.attempt
	fields := log.Fields{"delegation": a.DelegationID, "txid": strings.Join(a.Spenders(), ",")}
	err := a.Fail(ev.err)
	if err == nil {
		err = s.attempts.AddOrUpdate(s.ctx, &a)
	}
	s.logFailure(err, "record failed attempt", fields)
	delete(s.pending, a.ID)
	s.attemptsFailed++
	if chargesTemplate(ev.err) {
		s.record(a.DelegationID, false)
	}
	s.dequeue(a.DelegationID)
	if rotates(ev.err) {
		err := s.coins.Backoff(s.ctx, a.DelegationID, a.Coins, now.Add(s.limits.RetryDelay))
		s.logFailure(err, "backoff tuple", log.Fields{"delegation": a.DelegationID})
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
	err := s.attempts.AddOrUpdate(s.ctx, &a)
	s.logFailure(err, "record succeeded attempt", fields)
	delete(s.pending, a.ID)
	s.attemptsSucceeded++
	s.record(a.DelegationID, true)
	s.release(a.Coins, time.Time{})
	log.WithFields(fields).Info("attempt succeeded")
}

func (s *Service) record(delegationID int64, succeeded bool) {
	d, err := s.delegations.GetDelegation(s.ctx, delegationID)
	if !succeeded {
		s.templateFailures++
	}
	if err == nil {
		var disabled bool
		if disabled, err = s.templates.RecordOutcome(
			s.ctx, d.TemplateID, succeeded, s.limits.TemplateMaxFailures,
		); disabled {
			log.WithFields(log.Fields{
				"template": d.TemplateID, "failures": s.limits.TemplateMaxFailures,
			}).Warn("template disabled by its failures")
		}
	}
	s.logFailure(err, "record template outcome", log.Fields{"delegation": delegationID})
}

func (s *Service) retryIn(a delegation.Attempt, again bool) time.Duration {
	switch _, batched := a.Proof(); {
	case !batched:
		return s.limits.RetryDelay
	case again:
		return 0
	}
	return s.session.Duration
}

func observedSpend(p *pending) (string, error) {
	var agreed string
	for _, op := range p.attempt.Coins {
		by := p.spent[op]
		if by == "" {
			return "", nil
		}
		if agreed != "" && by != agreed {
			return "", errSpentApart
		}
		agreed = by
	}
	return agreed, nil
}

func witnessTx(tx *wire.MsgTx) bool {
	for _, in := range tx.TxIn {
		if len(in.Witness) > 0 {
			return true
		}
	}
	return false
}
