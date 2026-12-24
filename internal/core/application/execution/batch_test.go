package execution

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/arkade-os/arkd/pkg/ark-lib/tree"
	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/internal/core/domain/execution"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/stretchr/testify/require"
)

func TestStarted(t *testing.T) {
	floor, session := 1024*time.Second, time.Minute
	for _, tc := range []struct {
		name      string
		expiry    arklib.RelativeLocktime
		confirmed bool
	}{
		{name: "seconds below the floor", expiry: seconds(512)},
		{name: "blocks below the floor", expiry: blocks(1)},
		{name: "seconds at the floor", expiry: seconds(1024), confirmed: true},
		{name: "blocks above the floor", expiry: blocks(2), confirmed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ark := &countingSigner{}
			s := &Service{
				ark: ark, batchCosigner: "batchCosigner", ctx: t.Context(),
				events: make(chan any, 8), slots: make(chan struct{}, 2),
				limits:  Limits{MinBatchExpiry: floor},
				session: execution.Session{Duration: session},
			}
			b := newBatchWorker(s)
			for i, txid := range []string{"a", "b"} {
				b.intents[txid] = &registration{attempt: delegation.Attempt{
					DelegationID: int64(i + 1), Coins: []string{txid + ":0"},
					Txs: []delegation.Tx{{Txid: txid}},
				}}
			}

			b.started(ports.BatchStarted{
				ID: "batch", Selected: []string{"a", "b", "theirs"}, BatchExpiry: tc.expiry,
			})

			var failures []attemptFailed
			var taken []int64
			for range len(s.events) {
				switch ev := (<-s.events).(type) {
				case attemptFailed:
					failures = append(failures, ev)
				case selected:
					taken = append(taken, ev.delegations...)
				}
			}
			require.Empty(t, b.intents)
			if tc.confirmed {
				require.EqualValues(t, 2, ark.confirmed.Load())
				require.Equal(t, [][]string{{"a:0", "b:0", "batchCosigner"}}, ark.followed)
				require.Empty(t, failures)
				require.Equal(t, []int64{1, 2}, taken)
				require.NotNil(t, b.inFlight)
				require.Equal(t, tc.expiry, b.inFlight.expiry)
				require.Len(t, b.inFlight.intents, 2)
				return
			}
			require.Zero(t, ark.confirmed.Load())
			require.Empty(t, ark.followed)
			require.Nil(t, b.inFlight)
			require.Empty(t, taken)
			require.Len(t, failures, 2)
			for i, f := range failures {
				require.Equal(t, int64(i+1), f.attempt.DelegationID)
				require.ErrorContains(t, f.err, "below the minimum")
				require.False(t, chargesTemplate(f.err))
				require.False(t, rotates(f.err))
				require.Equal(t, session, f.retryIn)
			}
		})
	}
}

func TestSignatures(t *testing.T) {
	t.Run("signs once per batch", func(t *testing.T) {
		session := &countingSession{}
		ark := &countingSigner{}
		b := &batchWorker{
			s:        &Service{ark: ark, batchCosigner: "batchCosigner"},
			inFlight: &current{id: "batch", session: session},
		}
		ev := ports.TreeNoncesAggregated{ID: "batch"}

		b.signatures(ev)
		b.signatures(ev)

		require.Equal(t, 1, session.signs)
		require.Equal(t, 1, ark.submitted)
	})
}

type countingSession struct {
	tree.SignerSession
	signs int
}

func (s *countingSession) SetAggregatedNonces(tree.TreeNonces) {}

func (s *countingSession) Sign() (tree.TreePartialSigs, error) {
	s.signs++
	return tree.TreePartialSigs{}, nil
}

type countingSigner struct {
	ports.Signer
	submitted int
	confirmed atomic.Int32
	followed  [][]string
}

func (s *countingSigner) ConfirmRegistration(context.Context, string) error {
	s.confirmed.Add(1)
	return nil
}

func (s *countingSigner) UpdateTopics(_ context.Context, add, _ []string) error {
	s.followed = append(s.followed, add)
	return nil
}

func (s *countingSigner) SubmitTreeSignatures(
	context.Context, string, string, tree.TreePartialSigs,
) error {
	s.submitted++
	return nil
}

func seconds(value uint32) arklib.RelativeLocktime {
	return arklib.RelativeLocktime{Type: arklib.LocktimeTypeSecond, Value: value}
}

func blocks(value uint32) arklib.RelativeLocktime {
	return arklib.RelativeLocktime{Type: arklib.LocktimeTypeBlock, Value: value}
}
