package execution

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/stretchr/testify/require"
)

func TestReconcileAll(t *testing.T) {
	began := time.Unix(1_700_000_000, 0)
	fixtures := []struct {
		name                  string
		reconciledAsOf, since time.Time
		err                   error
		answered              bool
	}{
		{name: "every vtxo before arkd answers one", answered: true},
		{
			name:           "those updated since the last answer, less the overlap",
			reconciledAsOf: began, since: began.Add(-reconcileOverlap), answered: true,
		},
		{name: "arkd does not answer", err: errors.New("down")},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			indexer := &vtxosIndexer{err: f.err}
			s := &Service{
				indexer: indexer, coins: scriptCoins{scripts: []string{"aa"}}, ctx: t.Context(),
				events: make(chan any, 2), reconciledAsOf: f.reconciledAsOf,
			}

			before := time.Now()
			s.reconcileAll()
			s.wg.Wait()
			close(s.events)
			require.True(t, s.reconciling)
			require.Equal(t, []string{"aa"}, indexer.queried)
			require.Equal(t, f.since, indexer.since)
			var last any
			for ev := range s.events {
				last = ev
			}
			done, ok := last.(reconcileDone)
			require.True(t, ok)
			require.Equal(t, f.answered, done.answered)
			require.WithinRange(t, done.began, before, time.Now())
		})
	}
}

func TestReconcile(t *testing.T) {
	updated := time.Unix(1_700_000_000, 0)
	vtxo := ports.Output{Outpoint: "a:0", Script: "aa"}
	fixtures := []struct {
		name  string
		since time.Time
		vtxos []ports.Output
		err   error
		want  *reconciled
		ok    bool
	}{
		{
			name:  "every vtxo of every script",
			vtxos: []ports.Output{vtxo},
			want: &reconciled{
				vtxos: map[string][]ports.Output{"aa": {vtxo}, "bb": nil}, complete: true,
			},
			ok: true,
		},
		{
			name:  "only the vtxos updated since",
			since: updated,
			vtxos: []ports.Output{vtxo},
			want:  &reconciled{vtxos: map[string][]ports.Output{"aa": {vtxo}}},
			ok:    true,
		},
		{name: "nothing updated since", since: updated, ok: true},
		{name: "arkd does not answer", err: errors.New("down")},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			indexer := &vtxosIndexer{vtxos: f.vtxos, err: f.err}
			s := &Service{indexer: indexer, ctx: t.Context(), events: make(chan any, 1)}

			require.Equal(t, f.ok, s.reconcile([]string{"aa", "bb"}, f.since))
			require.Equal(t, []string{"aa", "bb"}, indexer.queried)
			require.Equal(t, f.since, indexer.since)
			if f.want == nil {
				require.Empty(t, s.events)
				return
			}
			require.Equal(t, *f.want, <-s.events)
		})
	}
}

func TestScriptsOf(t *testing.T) {
	t.Run("lists each script once", func(t *testing.T) {
		outputs := []ports.Output{
			vtxo("a:0", "aa", 1), vtxo("b:0", "bb", 1), vtxo("c:0", "aa", 1), vtxo("d:0", "cc", 1),
		}
		require.Equal(t, []string{"aa", "bb", "cc"}, scriptsOf(outputs))
	})
}

type scriptCoins struct {
	delegation.CoinRepository
	scripts []string
}

func (c scriptCoins) Scripts(context.Context, bool) ([]string, error) { return c.scripts, nil }
