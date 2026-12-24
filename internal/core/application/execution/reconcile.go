package execution

import (
	"maps"
	"slices"
	"time"

	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/internal/core/ports"
	log "github.com/sirupsen/logrus"
)

const (
	maxListings = 8
	// arkd stamps a vtxo's update with its own clock, read when the write began.
	reconcileOverlap = 10 * time.Minute
)

type reconnected struct{}

type reconcileDone struct {
	began    time.Time
	answered bool
}

type reconciled struct {
	vtxos    map[string][]ports.Output
	complete bool
}

type unspents struct {
	script, status string
	utxos          []ports.Output
}

func (s *Service) scriptEvent(ev ports.ScriptEvent, now time.Time) {
	log.WithFields(log.Fields{"txid": ev.Txid, "outputs": len(ev.Outputs)}).Debug("script event")
	s.update(scriptsOf(ev.Outputs), now, func(
		w delegation.Watched, owner func(delegation.Coin) delegation.Claim,
	) []delegation.Coin {
		return syncVtxos(w, ev.Outputs, false, owner)
	})
}

func (s *Service) newTip(tip delegation.Tip, now time.Time) {
	s.tip = tip
	coins, err := s.coins.Onchain(s.ctx)
	s.logFailure(err, "list onchain coins", nil)
	if err != nil {
		return
	}
	var changes []delegation.Coin
	for _, c := range coins {
		if next, changed := refresh(c, c.Height, s.tip, now); changed {
			changes = append(changes, next)
		}
	}
	s.persist(changes, now)
}

func (s *Service) scriptChanged(ev ports.ChainEvent) {
	known, watched, err := s.coins.ScriptStatus(s.ctx, ev.Script)
	s.logFailure(err, "read script status", log.Fields{"script": ev.Script})
	if err != nil {
		return
	}
	if !watched || known == ev.Status {
		return
	}
	s.listingFor[ev.Script] = ev.Status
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
	s.logFailure(err, "list unspents", log.Fields{"script": script})
	if err != nil {
		return
	}
	s.send(unspents{script: script, status: status, utxos: utxos})
}

func (s *Service) reconcileOnchain(ev unspents, now time.Time) {
	if want, ok := s.listingFor[ev.script]; !ok || want != ev.status {
		return
	}
	delete(s.listingFor, ev.script)
	if !s.update([]string{ev.script}, now, func(
		w delegation.Watched, owner func(delegation.Coin) delegation.Claim,
	) []delegation.Coin {
		return syncUtxos(w, ev.utxos, s.tip, now, owner)
	}) {
		return
	}
	err := s.coins.SetScriptStatus(s.ctx, ev.script, ev.status)
	s.logFailure(err, "store script status", nil)
}

func (s *Service) reconcileOffchain(ev reconciled, now time.Time) {
	s.update(slices.Collect(maps.Keys(ev.vtxos)), now, func(
		w delegation.Watched, owner func(delegation.Coin) delegation.Claim,
	) []delegation.Coin {
		return syncVtxos(w, ev.vtxos[w.Script], ev.complete, owner)
	})
}

func (s *Service) resubscribed() {
	log.Info("script subscription reconnected")
	if s.reconciling {
		s.reconcileAgain = true
	} else {
		s.reconcileAll()
	}
}

func (s *Service) reconcileEnded(ev reconcileDone) {
	log.Info("reconcile done")
	s.reconciling = false
	if ev.answered {
		s.reconciledAsOf = ev.began
	}
	if s.reconcileAgain {
		s.reconcileAgain = false
		s.reconcileAll()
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
		scripts, err := s.coins.Scripts(s.ctx, false)
		s.logFailure(err, "list scripts to reconcile", nil)
		s.send(reconcileDone{began: began, answered: err == nil && s.reconcile(scripts, since)})
	})
}

func (s *Service) reconcile(scripts []string, since time.Time) bool {
	vtxos := 0
	for start := 0; start < len(scripts); start += ports.MaxScripts {
		chunk := scripts[start:min(start+ports.MaxScripts, len(scripts))]
		found, err := s.indexer.Vtxos(s.ctx, chunk, since)
		s.logFailure(err, "reconcile coins", nil)
		if err != nil {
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

func (s *Service) update(
	scripts []string, now time.Time,
	f func(delegation.Watched, func(delegation.Coin) delegation.Claim) []delegation.Coin,
) bool {
	watched, err := s.coins.Watched(s.ctx, scripts)
	s.logFailure(err, "read watched scripts", nil)
	if err != nil {
		return false
	}
	var changes []delegation.Coin
	for _, w := range watched {
		changes = append(changes, f(w, s.ownerOf(w, now, delegation.Attempt{}))...)
	}
	s.persist(changes, now)
	return len(watched) > 0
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
	err := s.coins.Upsert(s.ctx, changes...)
	s.logFailure(err, "store coins", nil)
	for _, c := range changes {
		fields := log.Fields{"outpoint": c.Outpoint, "delegation": c.DelegationID}
		if c.Status != delegation.Spent {
			log.WithFields(fields).WithField("due", c.Due).Debug("coin stored")
			continue
		}
		log.WithFields(fields).WithField("spent_by", c.SpentBy).Debug("coin spent")
		err := s.coins.ClearBackoff(s.ctx, c.Outpoint)
		s.logFailure(err, "clear tuple backoff", log.Fields{"outpoint": c.Outpoint})
		s.withdraw(c.DelegationID, c.Outpoint)
		s.landing(c, now)
	}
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
