package execution

import (
	"strings"
	"testing"
	"time"

	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/internal/core/domain/execution"
	"github.com/stretchr/testify/require"
)

func TestEnqueue(t *testing.T) {
	reserve := 15 * time.Minute
	c := delegation.Coin{
		Outpoint: strings.Repeat("ab", 32) + ":0", DelegationID: 1, Amount: 1000,
		Due: now, ExpiresAt: now.Add(24 * time.Hour),
	}
	for _, tc := range []struct {
		name     string
		urgent   bool
		deadline time.Time
	}{
		{name: "renewal", deadline: c.ExpiresAt.Add(-reserve)},
		{name: "urgent", urgent: true, deadline: now},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{entries: map[int64]execution.Entry{}, limits: Limits{Reserve: reserve}}
			s.enqueue(intentReady{coins: []delegation.Coin{c}, urgent: tc.urgent})
			require.Equal(t, tc.deadline, s.entries[c.DelegationID].Deadline)
		})
	}
}
