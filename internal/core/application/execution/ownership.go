package execution

import (
	"slices"
	"time"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	delegationapp "github.com/arkade-os/executor/internal/core/application/delegation"
	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/pkg/template"
	"github.com/btcsuite/btcd/wire/v2"
	log "github.com/sirupsen/logrus"
)

var never = time.Unix(1<<40, 0)

func (s *Service) follow(d delegation.Delegation, now time.Time) {
	active := d.Status == delegation.StatusActive
	if active {
		err := s.coins.ClearDelegationBackoff(s.ctx, d.ID)
		s.logFailure(err, "clear delegation backoff", log.Fields{"id": d.ID})
	}
	if !active {
		s.withdraw(d.ID)
	}
	watched, err := s.moveScripts(inputScripts(d.Inputs), now, delegation.Attempt{})
	s.logFailure(err, "follow delegation", log.Fields{"id": d.ID})
	if err != nil {
		return
	}
	arkAdd, arkRemove := followChanges(d, watched, false)
	chainAdd, chainRemove := followChanges(d, watched, true)
	if len(arkAdd)+len(arkRemove)+len(chainAdd)+len(chainRemove) == 0 {
		return
	}
	log.WithFields(log.Fields{
		"id": d.ID, "status": d.Status, "add": len(arkAdd) + len(chainAdd),
		"remove": len(arkRemove) + len(chainRemove),
	}).Debug("delegation changed")
	if len(arkAdd)+len(arkRemove) > 0 {
		err := s.sub.Update(s.ctx, arkAdd, arkRemove)
		s.logFailure(err, "update the script subscription", nil)
	}
	if len(arkAdd) > 0 {
		s.wg.Go(func() { s.reconcile(arkAdd, time.Time{}) })
	}
	if len(chainAdd)+len(chainRemove) > 0 {
		err := s.chainSub.Update(s.ctx, chainAdd, chainRemove)
		s.logFailure(err, "update the chain subscription", nil)
	}
}

func (s *Service) yield(a delegation.Attempt, now time.Time) {
	d, err := s.delegations.GetDelegation(s.ctx, a.DelegationID)
	if err == nil {
		_, err = s.moveScripts(inputScripts(d.Inputs), now, a)
	}
	s.logFailure(err, "yield coins", log.Fields{"delegation": a.DelegationID})
}

func (s *Service) moveScripts(
	scripts []string, now time.Time, failed delegation.Attempt,
) ([]delegation.Watched, error) {
	watched, err := s.coins.Watched(s.ctx, scripts)
	if err != nil {
		return nil, err
	}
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
		return watched, err
	}
	for _, c := range moved {
		log.WithFields(log.Fields{
			"outpoint": c.Outpoint, "delegation": c.DelegationID, "due": c.Due,
		}).Debug("coin moved")
	}
	return watched, nil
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

func (s *Service) due(c delegation.Coin, now time.Time) time.Time {
	inst, err := s.delegations.Instance(s.ctx, c.DelegationID)
	if err != nil {
		log.WithError(err).WithField("delegation", c.DelegationID).Error("instantiate template")
		return now
	}
	return dueAt(inst.Template, c, now)
}

func followChanges(
	d delegation.Delegation, watched []delegation.Watched, onchain bool,
) (add, remove []string) {
	active := d.Status == delegation.StatusActive
	for _, in := range d.Inputs {
		if in.Script == "" || in.Onchain != onchain {
			continue
		}
		i := slices.IndexFunc(watched, func(w delegation.Watched) bool {
			return w.Script == in.Script && w.Onchain == onchain
		})
		switch {
		case !active && i < 0:
			remove = append(remove, in.Script)
		case active && i >= 0 && !slices.ContainsFunc(
			watched[i].Claims, func(c delegation.Claim) bool { return c.DelegationID != d.ID },
		):
			add = append(add, in.Script)
		}
	}
	slices.Sort(add)
	slices.Sort(remove)
	return slices.Compact(add), slices.Compact(remove)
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
