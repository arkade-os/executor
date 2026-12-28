package execution

import (
	"maps"
	"slices"
	"time"

	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/internal/core/domain/execution"
	log "github.com/sirupsen/logrus"
)

type intentReady struct {
	coins  []delegation.Coin
	urgent bool
}

type selected struct{ delegations []int64 }

func (s *Service) enqueue(ev intentReady) {
	e := execution.NewEntry(ev.coins, s.limits.Reserve)
	if ev.urgent {
		e.Deadline = e.Due
	}
	if _, ok := s.entries[e.DelegationID]; !ok {
		s.entries[e.DelegationID] = e
		log.WithFields(log.Fields{"delegation": e.DelegationID, "deadline": e.Deadline}).
			Debug("queued")
	}
}

func (s *Service) dequeue(delegationID int64) {
	delete(s.entries, delegationID)
}

func (s *Service) withdraw(delegationID int64, outpoints ...string) {
	e, ok := s.entries[delegationID]
	if !ok || e.Reserved {
		return
	}
	if len(outpoints) > 0 && !slices.ContainsFunc(
		e.Outpoints(), func(op string) bool { return slices.Contains(outpoints, op) },
	) {
		return
	}
	delete(s.entries, delegationID)
	s.release(e.Outpoints(), time.Time{})
}

func (s *Service) registerDue(now time.Time) {
	reserved, _ := s.counts()
	entries := s.plan(now).Registrations(now, max(s.session.MaxIntents-reserved, 0))
	if len(entries) > 0 {
		for i := range entries {
			entries[i].Reserved = true
			s.entries[entries[i].DelegationID] = entries[i]
		}
		s.batch.register(entries)
	}
}

func (s *Service) plan(now time.Time) execution.Plan {
	return execution.NewPlan(slices.Collect(maps.Values(s.entries)), s.session, now)
}

func (s *Service) counts() (reserved, queued int) {
	for _, e := range s.entries {
		if e.Reserved {
			reserved++
		} else {
			queued++
		}
	}
	return reserved, queued
}
