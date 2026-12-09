package daemon

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/arkade-os/arkd/pkg/ark-lib/arkfee"
	"github.com/arkade-os/arkd/pkg/ark-lib/script"
	"github.com/arkade-os/arkd/pkg/ark-lib/txsigner"
	clientlib "github.com/arkade-os/arkd/pkg/client-lib"
	"github.com/arkade-os/emulator/pkg/arkade"
	domain "github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ark stands in for arkd and its indexer: fixed keys on regtest, vtxos the test lands and spends,
// arkd's cap of 1000 scripts per call, offchain transactions it signs as the operator, and counters
// of what the daemon asked.
type ark struct {
	clientlib.Indexer

	mu                sync.Mutex
	operator          *btcec.PrivateKey
	deprecated        []deprecatedKey
	vtxos             map[string]clientlib.Vtxo
	txs               map[string]string
	subs              map[string]*subscription
	txStreams         map[int]chan clientlib.TransactionEvent
	vtxosDelay        time.Duration
	SubscriptionSizes []int
	VtxosChunks       []int
	VtxosAfter        []int64

	Submitted    []string
	Finalized    []string
	Cosigned     []string
	refuse       error
	hangSubmit   bool
	hangFinalize bool
	unreachable  bool
	intentFee    string
	boardingFee  string
	chain        *chain
	sessions     sessions
	once         sync.Once
}

var retiredEmulator = newKey(3)

type deprecatedKey struct {
	key    *btcec.PrivateKey
	cutoff time.Time
}

type subscription struct {
	scripts map[string]struct{}
	events  chan clientlib.ScriptEvent
}

func (a *ark) Ping(context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.unreachable {
		return status.Error(codes.Unavailable, "connection refused")
	}
	return nil
}

func (a *ark) FreshInfo(ctx context.Context) (ports.ArkInfo, error) { return a.Info(ctx) }

func (a *ark) Info(context.Context) (ports.ArkInfo, error) {
	a.mu.Lock()
	down, operator := a.unreachable, a.operator.PubKey()
	a.mu.Unlock()
	if down {
		return ports.ArkInfo{}, status.Error(codes.Unavailable, "connection refused")
	}
	unroll, err := (&script.CSVMultisigClosure{
		MultisigClosure: script.MultisigClosure{PubKeys: []*btcec.PublicKey{operator}},
		Locktime:        arklib.RelativeLocktime{Type: arklib.LocktimeTypeBlock, Value: 144},
	}).Script()
	if err != nil {
		return ports.ArkInfo{}, err
	}
	forfeitScript, err := txscript.PayToTaprootScript(newKey(2).PubKey())
	if err != nil {
		return ports.ArkInfo{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	deprecated := make([]domain.Signer, len(a.deprecated))
	for i, d := range a.deprecated {
		deprecated[i] = domain.Signer{Pubkey: d.key.PubKey(), Cutoff: d.cutoff}
	}
	return ports.ArkInfo{
		Network:             arklib.BitcoinRegTest,
		SignerPubkey:        operator,
		DeprecatedSigners:   deprecated,
		ForfeitPubkey:       newKey(2).PubKey(),
		ForfeitOutputScript: forfeitScript,
		Dust:                330,
		CheckpointTapscript: unroll,
		UnilateralExitDelay: arklib.RelativeLocktime{Type: arklib.LocktimeTypeBlock, Value: 144},
		SessionDuration:     a.sessions.duration,
		IntentFees: arkfee.Config{
			IntentOffchainInputProgram: a.intentFee, IntentOnchainInputProgram: a.boardingFee,
		},
	}, nil
}

// Deprecate has the signer keep signing with key, which arkd refuses past a non-zero cutoff.
func (a *ark) Deprecate(key *btcec.PrivateKey, cutoff time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.deprecated = slices.DeleteFunc(a.deprecated, func(d deprecatedKey) bool {
		return d.key.PubKey().IsEqual(key.PubKey())
	})
	a.deprecated = append(a.deprecated, deprecatedKey{key: key, cutoff: cutoff})
}

// Forget has the signer drop the deprecated key.
func (a *ark) Forget(key *btcec.PrivateKey) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.deprecated = slices.DeleteFunc(a.deprecated, func(d deprecatedKey) bool {
		return d.key.PubKey().IsEqual(key.PubKey())
	})
}

// Rotate makes key the signer key and deprecates the one it replaces.
func (a *ark) Rotate(key *btcec.PrivateKey, cutoff time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.deprecated = append(a.deprecated, deprecatedKey{key: a.operator, cutoff: cutoff})
	a.operator = key
}

func (a *ark) Unreachable(on bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.unreachable = on
}

func (a *ark) ChargeIntentFee(sats int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.intentFee = feeProgram(sats)
}

func (a *ark) ChargeBoardingFee(sats int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.boardingFee = feeProgram(sats)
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

// Refuse has arkd answer err to every intent and transaction it is asked to sign, until nil.
func (a *ark) Refuse(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refuse = err
}

// Hang has arkd answer no offchain transaction until its caller gives up: before it takes the
// transaction, or after it finalized it.
func (a *ark) Hang(before, after bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.hangSubmit, a.hangFinalize = before, after
}

func (a *ark) SubmitTx(
	ctx context.Context, arkTx string, checkpoints []string,
) (string, string, []string, error) {
	a.mu.Lock()
	hang := a.hangSubmit
	a.mu.Unlock()
	if hang {
		<-ctx.Done()
		return "", "", nil, ctx.Err()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refuse != nil {
		return "", "", nil, a.refuse
	}
	tweaked := a.tweakedKeys(arkTx)
	txid, signedArk, err := a.signAsServer(arkTx, tweaked...)
	if err != nil {
		return "", "", nil, status.Error(codes.InvalidArgument, err.Error())
	}
	signed := make([]string, len(checkpoints))
	for i, cp := range checkpoints {
		if _, signed[i], err = a.signAsServer(cp, tweaked...); err != nil {
			return "", "", nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}
	a.Submitted = append(a.Submitted, txid)
	return txid, signedArk, signed, nil
}

func (a *ark) FinalizeTx(ctx context.Context, txid string, _ []string) error {
	a.mu.Lock()
	a.Finalized = append(a.Finalized, txid)
	hang := a.hangFinalize
	a.mu.Unlock()
	if hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (a *ark) CosignOnchainTx(ctx context.Context, raw string) (string, error) {
	a.mu.Lock()
	refuse := a.refuse
	_, signed, err := a.signAsServer(raw, a.tweakedKeys(raw)...)
	a.mu.Unlock()
	if refuse != nil {
		return "", refuse
	}
	if err != nil {
		return "", status.Error(codes.InvalidArgument, err.Error())
	}
	ptx, err := psbt.NewFromRawBytes(strings.NewReader(signed), true)
	if err != nil {
		return "", status.Error(codes.InvalidArgument, err.Error())
	}
	for i, in := range ptx.Inputs {
		if len(in.TaprootScriptSpendSig) == 0 {
			return "", status.Errorf(codes.InvalidArgument, "input %d names no signer key", i)
		}
	}
	txid, err := a.chain.Broadcast(ctx, ptx.UnsignedTx)
	if err != nil {
		return "", status.Error(codes.Internal, "something went wrong, please retry")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Cosigned = append(a.Cosigned, txid)
	return txid, nil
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
		sub.events <- clientlib.ScriptEvent{Connection: &clientlib.StreamConnectionEvent{State: clientlib.StreamConnectionStateReconnected}}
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
	a.VtxosChunks = append(a.VtxosChunks, len(o.Scripts))
	a.VtxosAfter = append(a.VtxosAfter, o.After)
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
	id := fmt.Sprint(len(a.SubscriptionSizes) + 1)
	a.SubscriptionSizes = append(a.SubscriptionSizes, len(scripts))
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
		ch <- clientlib.TransactionEvent{ArkTx: &clientlib.TxNotification{TxData: clientlib.TxData{Txid: tx.UnsignedTx.TxHash().String(), Tx: raw}}}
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

func (a *ark) signAsServer(raw string, tweaked ...*btcec.PrivateKey) (string, string, error) {
	ptx, err := psbt.NewFromRawBytes(strings.NewReader(raw), true)
	if err != nil {
		return "", "", err
	}
	prevouts := map[wire.OutPoint]*wire.TxOut{}
	for i, in := range ptx.Inputs {
		prevouts[ptx.UnsignedTx.TxIn[i].PreviousOutPoint] = in.WitnessUtxo
	}
	hashes := txscript.NewTxSigHashes(ptx.UnsignedTx, txscript.NewMultiPrevOutFetcher(prevouts))
	for i, in := range ptx.Inputs {
		if len(in.TaprootLeafScript) != 1 {
			continue
		}
		for _, key := range append(a.signerKeys(), tweaked...) {
			if !bytes.Contains(
				in.TaprootLeafScript[0].Script, schnorr.SerializePubKey(key.PubKey()),
			) {
				continue
			}
			if err := txsigner.SignTapscriptInput(ptx, i, key, hashes); err != nil {
				return "", "", err
			}
		}
	}
	signed, err := ptx.B64Encode()
	return ptx.UnsignedTx.TxHash().String(), signed, err
}

func (a *ark) tweakedKeys(raw string) []*btcec.PrivateKey {
	ptx, err := psbt.NewFromRawBytes(strings.NewReader(raw), true)
	if err != nil {
		return nil
	}
	packet, _ := arkade.FindEmulatorPacket(ptx.UnsignedTx)
	var keys []*btcec.PrivateKey
	for _, entry := range packet {
		for _, signer := range a.signerKeys() {
			keys = append(keys, arkade.ComputeArkadeScriptPrivateKey(
				signer, arkade.ArkadeScriptHash(entry.Script),
			))
		}
	}
	return keys
}

func (a *ark) signerKeys() []*btcec.PrivateKey {
	keys := []*btcec.PrivateKey{a.operator}
	for _, d := range a.deprecated {
		keys = append(keys, d.key)
	}
	return keys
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
	return slices.Clone(a.VtxosChunks)
}

func (a *ark) vtxosAfter() []int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.VtxosAfter)
}

func (a *ark) subscriptionSizes() []int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.SubscriptionSizes)
}

func (a *ark) submitted() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.Submitted)
}

func (a *ark) finalized() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.Finalized)
}

func (a *ark) cosigned() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.Cosigned)
}

func (a *ark) spent(outpoint string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.vtxos[outpoint].Spent
}

func newArk() *ark {
	return &ark{
		operator:   newKey(1),
		deprecated: []deprecatedKey{{key: retiredEmulator}},
		vtxos:      map[string]clientlib.Vtxo{},
		txs:        map[string]string{},
		subs:       map[string]*subscription{},
		txStreams:  map[int]chan clientlib.TransactionEvent{},
		sessions:   newSessions(),
	}
}

func feeProgram(sats int) string {
	if sats <= 0 {
		return ""
	}
	return fmt.Sprintf("%d.0", sats)
}

func newKey(scalar uint32) *btcec.PrivateKey {
	var s btcec.ModNScalar
	s.SetInt(scalar)
	return btcec.PrivKeyFromScalar(&s)
}
