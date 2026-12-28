package v1

import (
	"maps"
	"slices"
	"time"

	"github.com/arkade-os/executor/pkg/template/internal/model"
	"github.com/arkade-os/executor/pkg/template/internal/version/v1/schema"
)

// DueAt is the schedule's due time, no earlier than a timestamp locktime or a relative lock in
// seconds; heights are the caller's to check.
func (i *Instance) DueAt(slot int, s *model.Source, now time.Time) time.Time {
	slot = i.firstCoin(slot)
	due := i.scheduleDue(slot, s, now)
	if i.locktime >= locktimeThreshold {
		due = later(due, time.Unix(int64(i.locktime), 0))
	}
	if seq := i.sequences[slot]; seq&seqDisabled == 0 && seq&seqSeconds != 0 &&
		!s.CreatedAt.IsZero() {
		due = later(due, s.CreatedAt.Add(time.Duration(seq&seqMask)*512*time.Second))
	}
	return due
}

// ExpiryLead is how long before its expiry the coin in slot becomes due, zero when its schedule
// does not wait for expiry.
func (i *Instance) ExpiryLead(slot int) time.Duration { return i.lead(i.firstCoin(slot)) }

func (c *compiler) schedules() error {
	if c.doc.Delegation == nil {
		return nil
	}
	s := c.doc.Delegation.Schedule
	for _, n := range slices.Sorted(maps.Keys(s)) {
		slot, err := c.inputIndex(n, "schedule")
		if err != nil {
			return err
		}
		sch := s[n]
		if err := c.schedule(&c.t.inputs[slot], &sch); err != nil {
			return err
		}
	}
	return nil
}

func (c *compiler) schedule(in *input, s *schema.Schedule) error {
	switch {
	case s.Immediate != nil:
		return nil
	case s.BeforeExpiry != nil && !in.onchain:
		var err error
		in.leadSeconds, err = c.intValue(*s.BeforeExpiry)
		return err
	case s.MinConfirmations != nil && in.onchain:
		in.minConfirmations = int(*s.MinConfirmations)
		return nil
	}
	return bad("the schedule does not fit the input")
}

func (i *Instance) lead(slot int) time.Duration {
	return time.Duration(i.intValue(i.tmpl.inputs[slot].leadSeconds)) * time.Second
}

func (i *Instance) scheduleDue(slot int, s *model.Source, now time.Time) time.Time {
	lead := i.lead(slot)
	if i.feeCap() > 0 && !s.CreatedAt.IsZero() {
		if life := s.Expiry.Sub(s.CreatedAt); life > 0 {
			lead = min(lead, life/2)
		}
	}
	switch {
	case lead > 0 && !s.Expiry.IsZero():
		return s.Expiry.Add(-lead)
	case lead > 0, s.Confirms < i.tmpl.inputs[slot].minConfirmations:
		return now.Add(time.Hour)
	case !s.CreatedAt.IsZero():
		return s.CreatedAt
	}
	return now
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
