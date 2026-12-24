package postgres

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/arkade-os/executor/internal/core/domain/delegation"
)

const (
	candidatesPerInput  = 4
	tuplesPerDelegation = 16
)

type inputSlots struct {
	id    int64
	slots [][]delegation.Coin
}

func pickTuples(coins []delegation.Coin, blocked map[string]bool, limit int) [][]delegation.Coin {
	if limit <= 0 || len(coins) == 0 {
		return nil
	}
	var out [][]delegation.Coin
	for _, g := range groupByInput(coins, candidatesPerInput) {
		tuple := firstTuple(g.id, g.slots, blocked)
		if tuple == nil {
			continue
		}
		out = append(out, tuple)
		if len(out) == limit {
			break
		}
	}
	return out
}

func everyTuple(coins []delegation.Coin, limit int) [][]delegation.Coin {
	var out [][]delegation.Coin
	for _, g := range groupByInput(coins, limit) {
		tuples := len(g.slots[0])
		for _, slot := range g.slots {
			slices.SortStableFunc(
				slot, func(a, b delegation.Coin) int { return a.Due.Compare(b.Due) },
			)
			tuples = min(tuples, len(slot))
		}
		for n := range tuples {
			tuple := make([]delegation.Coin, len(g.slots))
			for i, slot := range g.slots {
				tuple[i] = slot[n]
			}
			if !feasibleTuple(tuple) {
				continue
			}
			out = append(out, tuple)
			if len(out) == limit {
				return out
			}
		}
	}
	return out
}

func groupByInput(coins []delegation.Coin, perInput int) []inputSlots {
	var groups []inputSlots
	index := map[int64]int{}
	for _, c := range coins {
		i, ok := index[c.DelegationID]
		if !ok {
			i = len(groups)
			index[c.DelegationID] = i
			groups = append(groups, inputSlots{id: c.DelegationID})
		}
		g := &groups[i]
		for len(g.slots) <= c.Input {
			g.slots = append(g.slots, nil)
		}
		if len(g.slots[c.Input]) < perInput {
			g.slots[c.Input] = append(g.slots[c.Input], c)
		}
	}
	return groups
}

func firstTuple(id int64, slots [][]delegation.Coin, blocked map[string]bool) []delegation.Coin {
	if len(slots) == 0 {
		return nil
	}
	for _, slot := range slots {
		if len(slot) == 0 {
			return nil
		}
	}
	idx := make([]int, len(slots))
	for n := 0; n < tuplesPerDelegation; n++ {
		tuple := make([]delegation.Coin, len(slots))
		ops := make([]string, len(slots))
		for i, slot := range slots {
			tuple[i] = slot[idx[i]]
			ops[i] = tuple[i].Outpoint
		}
		if !blocked[backoffKey(id, ops)] && feasibleTuple(tuple) {
			return tuple
		}
		k := len(idx) - 1
		for k >= 0 {
			idx[k]++
			if idx[k] < len(slots[k]) {
				break
			}
			idx[k] = 0
			k--
		}
		if k < 0 {
			return nil
		}
	}
	return nil
}

func feasibleTuple(coins []delegation.Coin) bool {
	var due time.Time
	for _, c := range coins {
		if c.Due.After(due) {
			due = c.Due
		}
	}
	for _, c := range coins {
		if !c.Onchain && !c.ExpiresAt.IsZero() && !c.ExpiresAt.After(due) {
			return false
		}
	}
	return true
}

func backoffKey(delegationID int64, coins []string) string {
	return fmt.Sprintf("%d\x00%s", delegationID, strings.Join(coins, "\x00"))
}
