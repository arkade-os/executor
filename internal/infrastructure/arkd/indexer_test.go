package arkd

import (
	"context"
	"errors"
	"testing"
	"time"

	clientlib "github.com/arkade-os/arkd/pkg/client-lib"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/stretchr/testify/require"
)

func TestVtxos(t *testing.T) {
	fixtures := []struct {
		name  string
		since time.Time
		after int64
	}{
		{name: "every vtxo"},
		{
			name:  "those updated since, in milliseconds",
			since: time.UnixMilli(1_700_000_000_123), after: 1_700_000_000_123,
		},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			idx := &fakeIndexer{vtxos: []clientlib.Vtxo{{Script: "aa", Amount: 5}}}

			vtxos, err := NewIndexer(idx, nil).Vtxos(t.Context(), []string{"aa"}, f.since)
			require.NoError(t, err)
			require.Equal(t, []ports.Output{{Script: "aa", Amount: 5, Outpoint: ":0"}}, vtxos)
			require.Equal(t, []int64{f.after}, idx.after)
		})
	}
}

func TestTransactions(t *testing.T) {
	t.Run("passes ark transactions on", func(t *testing.T) {
		events := make(chan clientlib.TransactionEvent, 4)
		stopped := false
		w := NewIndexer(nil, fakeStream{events: events, stop: func() { stopped = true }})
		txs, stop, err := w.Transactions(t.Context())
		require.NoError(t, err)

		events <- clientlib.TransactionEvent{
			CommitmentTx: &clientlib.TxNotification{TxData: clientlib.TxData{Tx: "commitment"}},
		}
		events <- clientlib.TransactionEvent{Err: errors.New("cut")}
		events <- clientlib.TransactionEvent{Connection: &clientlib.StreamConnectionEvent{}}
		events <- clientlib.TransactionEvent{
			ArkTx: &clientlib.TxNotification{TxData: clientlib.TxData{Tx: "ark"}},
		}
		require.Equal(t, "ark", <-txs)

		stop()
		require.True(t, stopped)
		close(events)
		_, open := <-txs
		require.False(t, open)
	})

	t.Run("fails to open", func(t *testing.T) {
		w := NewIndexer(nil, fakeStream{err: errors.New("down")})
		_, _, err := w.Transactions(t.Context())
		require.Error(t, err)
	})
}

func TestToOutput(t *testing.T) {
	v := clientlib.Vtxo{Script: "aa", Amount: 1, ArkTxid: "ark"}
	require.False(t, toOutput(v).Spent)
	require.Empty(t, toOutput(v).SpentBy, "a present vtxo is spent by nothing")

	v.Spent = true
	require.Equal(t, "ark", toOutput(v).SpentBy)
	v.SpentBy = "by"
	require.Equal(t, "ark", toOutput(v).SpentBy, "the ark tx, not its checkpoint")
	v.SettledBy = "commitment"
	require.Equal(t, "commitment", toOutput(v).SpentBy, "the batch, not its forfeit")
	require.Equal(t, "by", toOutput(clientlib.Vtxo{Spent: true, SpentBy: "by"}).SpentBy)

	for _, set := range []func(*clientlib.Vtxo){
		func(v *clientlib.Vtxo) { v.Swept = true }, func(v *clientlib.Vtxo) { v.Unrolled = true },
	} {
		gone := clientlib.Vtxo{Script: "aa"}
		set(&gone)
		require.True(t, toOutput(gone).Spent)
	}
	require.True(t, toOutput(clientlib.Vtxo{Swept: true}).Swept)
	require.False(t, toOutput(clientlib.Vtxo{Unrolled: true}).Swept)
}

type fakeStream struct {
	events chan clientlib.TransactionEvent
	stop   func()
	err    error
}

func (f fakeStream) GetTransactionsStream(
	context.Context,
) (<-chan clientlib.TransactionEvent, func(), error) {
	return f.events, f.stop, f.err
}
