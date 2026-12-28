package electrum

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func TestScriptHashReversesSha256(t *testing.T) {
	hash, err := scriptHash("5120" + strings.Repeat("11", 32))
	require.NoError(t, err)
	require.Equal(t, "994a2bf6fea18f26cf5a88124cfb2d9f993b3717641b9be3b5c2a963a987c9e8", hash)
	_, err = scriptHash("zz")
	require.Error(t, err)
}

func TestUnspentsKeepHeightsAndMempool(t *testing.T) {
	srv := newServer(t, func(string, []any) (any, *rpcError) {
		return []map[string]any{
			{"tx_hash": "t1", "tx_pos": 0, "height": 120, "value": 5},
			{"tx_hash": "t2", "tx_pos": 3, "height": 0, "value": 6},
			{"tx_hash": "t3", "tx_pos": 0, "height": -1, "value": 7},
		}, nil
	})
	w := newTestWatcher(t, srv)
	utxos, err := w.Unspents(t.Context(), "aa")
	require.NoError(t, err)
	require.Equal(t, []ports.Output{
		{Outpoint: "t1:0", Script: "aa", Amount: 5, Height: 120},
		{Outpoint: "t2:3", Script: "aa", Amount: 6},
		{Outpoint: "t3:0", Script: "aa", Amount: 7},
	}, utxos)
	_, err = w.Unspents(t.Context(), "zz")
	require.Error(t, err)
}

func TestSubscribePushesTipThenStatuses(t *testing.T) {
	srv := newChain(t, 100)
	srv.status = map[string]any{scriptHashOf(t, "aa"): "s-aa", scriptHashOf(t, "bb"): nil}
	w := newTestWatcher(t, srv)
	sub, err := w.Subscribe(t.Context(), []string{"aa", "bb"})
	require.NoError(t, err)
	defer sub.Stop()

	tip := next(t, sub).Tip
	require.NotNil(t, tip)
	require.Equal(t, int64(100), tip.Height)
	require.Equal(t, time.Unix(1_700_001_000, 0), tip.Time)
	require.Equal(
		t, time.Unix(1_700_000_950, 0), tip.MedianTime, "the sixth of the last eleven blocks",
	)
	statuses := map[string]string{}
	for range 2 {
		ev := next(t, sub)
		statuses[ev.Script] = ev.Status
	}
	require.Equal(t, map[string]string{"aa": "s-aa", "bb": ""}, statuses)

	_, err = w.Subscribe(t.Context(), nil)
	require.ErrorIs(t, err, errSubscribed)
}

func TestNotificationsReachTheSubscription(t *testing.T) {
	srv := newChain(t, 100)
	w := newTestWatcher(t, srv)
	sub, err := w.Subscribe(t.Context(), []string{"aa"})
	require.NoError(t, err)
	defer sub.Stop()
	for range 2 {
		next(t, sub)
	}

	srv.height = 101
	srv.push("blockchain.headers.subscribe", map[string]any{"height": 101, "hex": ""})
	require.Equal(t, int64(101), next(t, sub).Tip.Height)
	srv.push("blockchain.scripthash.subscribe", scriptHashOf(t, "aa"), "s2")
	require.Equal(t, ports.ChainEvent{Script: "aa", Status: "s2"}, next(t, sub))
	srv.push("blockchain.scripthash.subscribe", scriptHashOf(t, "other"), "s3")
	srv.push("blockchain.unknown", 1)
	srv.push("blockchain.headers.subscribe", "garbage")
	srv.push("blockchain.scripthash.subscribe", "garbage")
	srv.push("blockchain.scripthash.subscribe", scriptHashOf(t, "aa"), nil)
	require.Equal(t, ports.ChainEvent{Script: "aa"}, next(t, sub), "the ones before it say nothing")
}

func TestSubscribeBatchesInChunks(t *testing.T) {
	srv := newChain(t, 100)
	w := newTestWatcher(t, srv)
	scripts := make([]string, 700)
	for i := range scripts {
		scripts[i] = fmt.Sprintf("5120%064x", i)
	}
	sub, err := w.Subscribe(t.Context(), scripts)
	require.NoError(t, err)
	defer sub.Stop()
	require.NotNil(t, next(t, sub).Tip)
	seen := map[string]bool{}
	for range scripts {
		seen[next(t, sub).Script] = true
	}
	require.Len(t, seen, 700)
	require.Equal(t, []int{345, 345, 10}, srv.batchSizes())
}

func TestUpdateSubscribesAddedAndUnsubscribesRemoved(t *testing.T) {
	srv := newChain(t, 100)
	srv.status = map[string]any{scriptHashOf(t, "bb"): "s-bb"}
	w := newTestWatcher(t, srv)
	sub, err := w.Subscribe(t.Context(), []string{"aa"})
	require.NoError(t, err)
	defer sub.Stop()
	for range 2 {
		next(t, sub)
	}

	require.NoError(t, sub.Update(t.Context(), []string{"bb"}, []string{"aa"}))
	require.Equal(t, ports.ChainEvent{Script: "bb", Status: "s-bb"}, next(t, sub))
	require.Equal(
		t, []string{scriptHashOf(t, "aa")}, srv.paramsOf("blockchain.scripthash.unsubscribe"),
	)
	srv.push("blockchain.scripthash.subscribe", scriptHashOf(t, "aa"), "late")
	srv.push("blockchain.scripthash.subscribe", scriptHashOf(t, "bb"), "s2")
	require.Equal(
		t, ports.ChainEvent{Script: "bb", Status: "s2"}, next(t, sub),
		"a removed script is not reported",
	)
	require.Error(t, sub.Update(t.Context(), []string{"zz"}, nil))
	require.Error(t, sub.Update(t.Context(), nil, []string{"zz"}))

	sub.Stop()
	_, err = w.Subscribe(t.Context(), nil)
	require.NoError(t, err, "a stopped subscription can be replaced")
}

func TestReconnectSubscribesAgainAndReportsStatuses(t *testing.T) {
	srv := newChain(t, 100)
	srv.status = map[string]any{scriptHashOf(t, "aa"): "s1", scriptHashOf(t, "bb"): "t1"}
	w := newTestWatcher(t, srv)
	sub, err := w.Subscribe(t.Context(), []string{"aa", "bb"})
	require.NoError(t, err)
	defer sub.Stop()
	for range 3 {
		next(t, sub)
	}

	srv.setStatus(scriptHashOf(t, "aa"), "s2")
	srv.height = 103
	srv.drop()
	tip := next(t, sub).Tip
	require.NotNil(t, tip)
	require.Equal(t, int64(103), tip.Height)
	statuses := map[string]string{}
	for range 2 {
		ev := next(t, sub)
		statuses[ev.Script] = ev.Status
	}
	require.Equal(
		t, map[string]string{"aa": "s2", "bb": "t1"}, statuses,
		"every script reports its status again",
	)
	require.Equal(t, 2, srv.connections())
	require.Len(t, srv.paramsOf("server.version"), 2, "the handshake is repeated")
}

func TestSpender(t *testing.T) {
	spent := wire.OutPoint{Hash: [32]byte{3}, Index: 1}
	other := wire.NewMsgTx(2)
	other.AddTxIn(&wire.TxIn{})
	spender := wire.NewMsgTx(2)
	spender.AddTxIn(&wire.TxIn{PreviousOutPoint: spent})
	raw := map[string]string{}
	for _, tx := range []*wire.MsgTx{other, spender} {
		var buf bytes.Buffer
		require.NoError(t, tx.Serialize(&buf))
		raw[tx.TxHash().String()] = hex.EncodeToString(buf.Bytes())
	}
	history := []map[string]string{
		{"tx_hash": "gone"},
		{"tx_hash": spender.TxHash().String()},
		{"tx_hash": other.TxHash().String()},
	}
	srv := newServer(t, func(method string, params []any) (any, *rpcError) {
		switch method {
		case "blockchain.scripthash.get_history":
			return history, nil
		case "blockchain.transaction.get":
			if hexTx, ok := raw[params[0].(string)]; ok {
				return hexTx, nil
			}
			return nil, &rpcError{Code: 1, Message: "missing"}
		}
		return nil, nil
	})
	w := newTestWatcher(t, srv)
	got, err := w.Spender(t.Context(), "51", spent.String())
	require.NoError(t, err)
	require.Equal(t, spender.TxHash().String(), got)

	none, err := w.Spender(t.Context(), "51", wire.OutPoint{Hash: [32]byte{9}}.String())
	require.NoError(t, err)
	require.Empty(t, none)
}

func TestTransaction(t *testing.T) {
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Hash: [32]byte{1}}})
	tx.AddTxOut(wire.NewTxOut(1000, []byte{0x51}))
	tx.AddTxOut(wire.NewTxOut(0, make([]byte, 2*bufio.MaxScanTokenSize)))
	var buf bytes.Buffer
	require.NoError(t, tx.Serialize(&buf))
	srv := newServer(t, func(method string, params []any) (any, *rpcError) {
		if method == "blockchain.transaction.get" {
			return hex.EncodeToString(buf.Bytes()), nil
		}
		return nil, nil
	})
	w := newTestWatcher(t, srv)

	got, err := w.Transaction(t.Context(), tx.TxHash().String())
	require.NoError(t, err)
	require.Equal(t, tx.TxHash(), got.TxHash())

	_, err = w.Transaction(t.Context(), wire.NewMsgTx(2).TxHash().String())
	require.Error(t, err, "the server answers with another transaction")
}

func TestTransactionRefusesGarbage(t *testing.T) {
	answer := any("zz")
	srv := newServer(t, func(string, []any) (any, *rpcError) { return answer, nil })
	w := newTestWatcher(t, srv)
	_, err := w.Transaction(t.Context(), "t")
	require.Error(t, err)
	answer = "0100"
	_, err = w.Transaction(t.Context(), "t")
	require.Error(t, err)
	answer = 5
	_, err = w.Transaction(t.Context(), "t")
	require.Error(t, err)
}

func TestTipNearGenesisUsesWhatThereIs(t *testing.T) {
	srv := newChain(t, 2)
	w := newTestWatcher(t, srv)
	tip, err := w.Tip(t.Context())
	require.NoError(t, err)
	require.Equal(t, int64(2), tip.Height)
	require.Equal(t, time.Unix(1_700_000_010, 0), tip.MedianTime)
}

func TestTipRefusesMalformedHeaders(t *testing.T) {
	srv := newChain(t, 100)
	srv.headersHex = "abcd"
	w := newTestWatcher(t, srv)
	_, err := w.Tip(t.Context())
	require.ErrorContains(t, err, "malformed")
}

func TestBroadcastSendsTheRawTransaction(t *testing.T) {
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{})
	tx.AddTxOut(wire.NewTxOut(1000, []byte{0x51}))
	var raw bytes.Buffer
	require.NoError(t, tx.Serialize(&raw))
	srv := newServer(t, func(method string, params []any) (any, *rpcError) {
		if method != "blockchain.transaction.broadcast" {
			return nil, nil
		}
		require.Equal(t, []any{hex.EncodeToString(raw.Bytes())}, params)
		return tx.TxHash().String(), nil
	})
	txid, err := newTestWatcher(t, srv).Broadcast(t.Context(), tx)
	require.NoError(t, err)
	require.Equal(t, tx.TxHash().String(), txid)
}

func TestFeeRateConvertsBTCPerKvBAndFloorsAtOne(t *testing.T) {
	for estimate, want := range map[float64]float64{0.0002: 20, -1: 1, 0.000001: 1} {
		srv := newServer(t, func(method string, params []any) (any, *rpcError) {
			if method != "blockchain.estimatefee" {
				return nil, nil
			}
			require.Equal(t, []any{float64(2)}, params)
			return estimate, nil
		})
		rate, err := newTestWatcher(t, srv).FeeRate(t.Context())
		require.NoError(t, err)
		require.InDelta(t, want, rate, 1e-9, "estimate %v", estimate)
	}
}
