package health

import (
	"context"
	"errors"
	"testing"
	"time"

	executionapp "github.com/arkade-os/executor/internal/core/application/execution"
	"github.com/stretchr/testify/require"
)

func TestCheck(t *testing.T) {
	t.Run("names every dependency with its error", func(t *testing.T) {
		dbErr := errors.New("db down")
		c := NewChecker(pinger{err: dbErr}, newLoop())

		entries := c.Check(t.Context())
		require.Len(t, entries, 4)
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name
		}
		require.Equal(t, []string{"db", "arkd", "electrum", "loop"}, names)
		require.Equal(t, dbErr, entries[0].Err)
		require.NoError(t, entries[1].Err, "the batch events are not lost")
		require.Error(t, entries[2].Err, "no chain connection")
		require.NoError(t, entries[3].Err)
		require.False(t, Healthy(entries))

		entries[0].Err, entries[2].Err = nil, nil
		require.True(t, Healthy(entries))
	})
	t.Run("bounds a slow dependency", func(t *testing.T) {
		c := NewChecker(pinger{wait: true}, newLoop())
		c.timeout = 50 * time.Millisecond
		start := time.Now()
		entries := c.Check(t.Context())
		require.Less(t, time.Since(start), time.Second)
		require.ErrorIs(t, entries[0].Err, context.DeadlineExceeded)
		require.NoError(t, entries[1].Err)
	})
}

type pinger struct {
	err  error
	wait bool
}

func (p pinger) Ping(ctx context.Context) error {
	if p.wait {
		<-ctx.Done()
		return ctx.Err()
	}
	return p.err
}

func newLoop() *executionapp.Service {
	return executionapp.NewService(
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, executionapp.Limits{},
	)
}
