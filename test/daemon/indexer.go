package daemon

import (
	"context"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	clientlib "github.com/arkade-os/arkd/pkg/client-lib"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

type subscription struct {
	scripts map[string]struct{}
	events  chan clientlib.ScriptEvent
}

func (a *ark) Fund(script string, amount uint64, expiresAt time.Time) string {
	return a.FundAged(script, amount, 0, expiresAt)
}

func (a *ark) FundAged(
	script string, amount uint64, age time.Duration, expiresAt time.Time,
) string {
	pkScript, err := hex.DecodeString(script)
	if err != nil {
		panic(err)
	}
	tx := wire.NewMsgTx(3)
	tx.AddTxIn(
		&wire.TxIn{PreviousOutPoint: wire.OutPoint{Hash: [32]byte{byte(len(a.txs))}, Index: 0}},
	)
	tx.AddTxOut(wire.NewTxOut(int64(amount), pkScript))
	ptx, err := psbt.NewFromUnsignedTx(tx)
	if err != nil {
		panic(err)
	}
	raw, err := ptx.B64Encode()
	if err != nil {
		panic(err)
	}
	txid := tx.TxHash().String()
	a.mu.Lock()
	a.txs[txid] = raw
	a.mu.Unlock()
	outpoint := txid + ":0"
	a.landAt(script, outpoint, amount, time.Now().Add(-age), expiresAt)
	return outpoint
}

func (a *ark) GetVirtualTxs(
	_ context.Context, txids []string, _ ...clientlib.PageOption,
) (*clientlib.VirtualTxsResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	resp := &clientlib.VirtualTxsResponse{}
	for _, txid := range txids {
		if raw, ok := a.txs[txid]; ok {
			resp.Txs = append(resp.Txs, raw)
		}
	}
	return resp, nil
}

func (a *ark) Land(script, outpoint string, amount uint64, expiresAt time.Time) {
	a.landAt(script, outpoint, amount, time.Now(), expiresAt)
}

func (a *ark) Spend(outpoint, txid string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	v := a.vtxos[outpoint]
	v.Spent, v.SpentBy = true, txid
	a.vtxos[outpoint] = v
	a.push(
		v.Script,
		clientlib.ScriptEvent{
			Data: &clientlib.ScriptEventData{Txid: txid, SpentVtxos: []clientlib.Vtxo{v}},
		},
	)
}

func (a *ark) Reconnect() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, sub := range a.subs {
		sub.events <- clientlib.ScriptEvent{Connection: &clientlib.StreamConnectionEvent{
			State: clientlib.StreamConnectionStateReconnected,
		}}
	}
}

func (a *ark) GetVtxos(
	ctx context.Context, opts ...clientlib.GetVtxosOption,
) (*clientlib.VtxosResponse, error) {
	o, err := clientlib.ApplyGetVtxosOptions(opts...)
	if err != nil {
		return nil, err
	}
	if len(o.Scripts) == 0 || len(o.Scripts) > ports.MaxScripts {
		return nil, fmt.Errorf(
			"arkd takes 1 to %d scripts, got %d", ports.MaxScripts, len(o.Scripts),
		)
	}
	a.mu.Lock()
	delay := a.vtxosDelay
	a.mu.Unlock()
	select {
	case <-time.After(delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sinceRestart.vtxosChunks = append(a.sinceRestart.vtxosChunks, len(o.Scripts))
	a.sinceRestart.vtxosAfter = append(a.sinceRestart.vtxosAfter, o.After)
	resp := &clientlib.VtxosResponse{}
	asked := make(map[string]struct{}, len(o.Scripts))
	for _, script := range o.Scripts {
		asked[script] = struct{}{}
	}
	for _, v := range a.vtxos {
		if _, ok := asked[v.Script]; ok {
			resp.Vtxos = append(resp.Vtxos, v)
		}
	}
	return resp, nil
}

func (a *ark) NewSubscription(
	_ context.Context, scripts []string,
) (string, <-chan clientlib.ScriptEvent, func(), error) {
	if len(scripts) == 0 || len(scripts) > ports.MaxScripts {
		return "", nil, nil, fmt.Errorf(
			"arkd takes 1 to %d scripts, got %d", ports.MaxScripts, len(scripts),
		)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	id := fmt.Sprint(len(a.sinceRestart.subscriptionSizes) + 1)
	a.sinceRestart.subscriptionSizes = append(a.sinceRestart.subscriptionSizes, len(scripts))
	sub := &subscription{
		scripts: map[string]struct{}{},
		events:  make(chan clientlib.ScriptEvent, 1024),
	}
	for _, script := range scripts {
		sub.scripts[script] = struct{}{}
	}
	a.subs[id] = sub
	stop := func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.subs, id)
	}
	return id, sub.events, stop, nil
}

func (a *ark) UpdateSubscription(_ context.Context, id string, add, remove []string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	sub, ok := a.subs[id]
	if !ok {
		return fmt.Errorf("subscription %s not found", id)
	}
	for _, script := range remove {
		delete(sub.scripts, script)
	}
	for _, script := range add {
		sub.scripts[script] = struct{}{}
	}
	if len(sub.scripts) > ports.MaxScripts {
		return fmt.Errorf("subscription %s exceeds %d scripts", id, ports.MaxScripts)
	}
	return nil
}

func (a *ark) Close() {}

func (a *ark) GetTransactionsStream(
	context.Context,
) (<-chan clientlib.TransactionEvent, func(), error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := len(a.txStreams) + 1
	for a.txStreams[id] != nil {
		id++
	}
	ch := make(chan clientlib.TransactionEvent, 64)
	a.txStreams[id] = ch
	return ch, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.txStreams[id] == ch {
			delete(a.txStreams, id)
			close(ch)
		}
	}, nil
}

func (a *ark) Stream(tx *psbt.Packet) {
	raw, err := tx.B64Encode()
	if err != nil {
		panic(err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, ch := range a.txStreams {
		ch <- clientlib.TransactionEvent{ArkTx: &clientlib.TxNotification{
			TxData: clientlib.TxData{Txid: tx.UnsignedTx.TxHash().String(), Tx: raw},
		}}
	}
}

func (a *ark) Streaming() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.txStreams)
}

func (a *ark) Subscriptions() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.subs)
}

func (a *ark) SubscriptionSizes() []int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.sinceRestart.subscriptionSizes)
}

func (a *ark) landAt(script, outpoint string, amount uint64, createdAt, expiresAt time.Time) {
	v := clientlib.Vtxo{Script: script, Amount: amount, CreatedAt: createdAt, ExpiresAt: expiresAt}
	txid, vout, _ := strings.Cut(outpoint, ":")
	n, _ := strconv.Atoi(vout)
	v.Txid, v.VOut = txid, uint32(n)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.vtxos[outpoint] = v
	a.push(
		script,
		clientlib.ScriptEvent{
			Data: &clientlib.ScriptEventData{Txid: v.Txid, NewVtxos: []clientlib.Vtxo{v}},
		},
	)
}

func (a *ark) push(script string, ev clientlib.ScriptEvent) {
	for _, sub := range a.subs {
		if _, ok := sub.scripts[script]; ok {
			sub.events <- ev
		}
	}
}

func (a *ark) vtxosChunks() []int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.sinceRestart.vtxosChunks)
}

func (a *ark) vtxosAfter() []int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.sinceRestart.vtxosAfter)
}

func (a *ark) spent(outpoint string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.vtxos[outpoint].Spent
}
