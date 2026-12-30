//go:build e2e

package e2e

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/arkade-os/arkd/pkg/ark-lib/txutils"
	clientlib "github.com/arkade-os/arkd/pkg/client-lib"
	offchaintx "github.com/arkade-os/arkd/pkg/client-lib/offchain-tx"
	executorv1 "github.com/arkade-os/executor/api-spec/protobuf/gen/executor/v1"
	"github.com/arkade-os/executor/internal/config"
	template "github.com/arkade-os/executor/pkg/template"
	"github.com/arkade-os/executor/pkg/template/ecies"
	"github.com/arkade-os/executor/pkg/template/packets"
	"github.com/arkade-os/executor/templates"
	"github.com/arkade-os/executor/test/daemon"
	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/stretchr/testify/require"
)

// nothing is due: only the subscription can wake the daemon
func TestVHTLCClaimIsPrompt(t *testing.T) {
	paid, took := swapClaim(t, start(t), fixture(t, "vhtlc_claim.json"))
	require.EqualValues(t, 10_000, paid.Amount)
	require.Less(t, took, 30*time.Second)
}

func TestDefaultHTLCClaim(t *testing.T) {
	d := start(t)
	alice := fundedWallet(t)
	for _, def := range defaultTemplates(t, "htlc.json") {
		t.Run(def.compiler, func(t *testing.T) {
			swap := newHTLC(t, d, def.templateID)

			w := registerDelegation(t, d, def.templateID, swap.variables)
			funding, err := alice.SendOffChain(
				t.Context(), []clientlib.Receiver{{To: w.Inputs[0].Address, Amount: 10_000}},
			)
			require.NoError(t, err)
			paid := waitForVtxo(t, d, hex.EncodeToString(swap.receiverScript), funding)
			require.EqualValues(t, 10_000, paid.Amount)
			requirePreimage(t, d, paid, swap)
			oneSucceeded(t, d, w.Id)
		})
	}
}

func TestDefaultHTLCClaimSkipsACoinBelowTheLeastAmount(t *testing.T) {
	d := start(t, func(c *config.Config) { c.Execution.TemplateMaxFailures = 1 })
	claim := defaultTemplate(t, "htlc.json")
	alice := fundedWallet(t)

	short := newHTLC(t, d, claim)
	w := registerDelegation(t, d, claim, short.variables)
	funding, err := alice.SendOffChain(
		t.Context(), []clientlib.Receiver{{To: w.Inputs[0].Address, Amount: 9_999}},
	)
	require.NoError(t, err)
	neverSpent(t, d, funding+":0")
	require.Empty(t, vtxosAt(t, d, hex.EncodeToString(short.receiverScript)), "nothing was paid")

	control := newHTLC(t, d, claim)
	w = registerDelegation(t, d, claim, control.variables)
	funding, err = alice.SendOffChain(
		t.Context(), []clientlib.Receiver{{To: w.Inputs[0].Address, Amount: 10_000}},
	)
	require.NoError(t, err)
	paid := waitForVtxo(t, d, hex.EncodeToString(control.receiverScript), funding)
	require.EqualValues(t, 10_000, paid.Amount, "the short coin did not disable the template")
}

func TestDefaultHTLCClaimOfAnAsset(t *testing.T) {
	d := start(t)
	alice := fundedWallet(t)
	issued, err := alice.IssueAsset(t.Context(), assetAmount, nil, nil)
	require.NoError(t, err)
	held := clientlib.Asset{AssetId: issued.IssuedAssets[0].String(), Amount: assetAmount}

	claim := defaultTemplate(t, "htlc.json")
	swap := newHTLC(t, d, claim)
	swap.holds(t, held)
	w := registerDelegation(t, d, claim, swap.variables)
	funding, err := alice.SendOffChain(t.Context(), []clientlib.Receiver{
		{To: w.Inputs[0].Address, Amount: 10_000, Assets: []clientlib.Asset{held}},
	})
	require.NoError(t, err)
	paid := waitForVtxo(t, d, hex.EncodeToString(swap.receiverScript), funding)
	require.EqualValues(t, 10_000, paid.Amount)
	require.Equal(t, []clientlib.Asset{held}, paid.Assets)
	requirePreimage(t, d, paid, swap)
	oneSucceeded(t, d, w.Id)
}

func TestDefaultHTLCClaimSkipsACoinWithoutTheAsset(t *testing.T) {
	d := start(t, func(c *config.Config) { c.Execution.TemplateMaxFailures = 1 })
	claim := defaultTemplate(t, "htlc.json")
	alice := fundedWallet(t)
	issued, err := alice.IssueAsset(t.Context(), assetAmount, nil, nil)
	require.NoError(t, err)
	held := clientlib.Asset{AssetId: issued.IssuedAssets[0].String(), Amount: assetAmount}

	bare := newHTLC(t, d, claim)
	bare.holds(t, held)
	w := registerDelegation(t, d, claim, bare.variables)
	funding, err := alice.SendOffChain(
		t.Context(), []clientlib.Receiver{{To: w.Inputs[0].Address, Amount: 10_000}},
	)
	require.NoError(t, err)
	neverSpent(t, d, funding+":0")
	require.Empty(t, vtxosAt(t, d, hex.EncodeToString(bare.receiverScript)), "nothing was paid")

	control := newHTLC(t, d, claim)
	control.holds(t, held)
	w = registerDelegation(t, d, claim, control.variables)
	funding, err = alice.SendOffChain(t.Context(), []clientlib.Receiver{
		{To: w.Inputs[0].Address, Amount: 10_000, Assets: []clientlib.Asset{held}},
	})
	require.NoError(t, err)
	paid := waitForVtxo(t, d, hex.EncodeToString(control.receiverScript), funding)
	require.Equal(
		t, []clientlib.Asset{held}, paid.Assets, "the bare coin did not disable the template",
	)
}

func TestDefaultOnchainHTLCClaim(t *testing.T) {
	d := start(t)
	v2 := registerTemplate(t, d, "htlc_onchain_v2.json")
	defs := append(
		defaultTemplates(t, "htlc_onchain.json"), compiledDefault{"registered v2 P2WPKH", v2},
	)
	for _, def := range defs {
		t.Run(def.compiler, func(t *testing.T) {
			swap := newHTLC(t, d, def.templateID)
			swap.variables["min_claim_sat"] = daemon.ScriptNum(18_000)
			swap.variables["claim_fee_cap_sat"] = daemon.ScriptNum(2_000)
			var addr address.Address
			var err error
			if def.templateID == v2 {
				hash := make([]byte, 20)
				_, err = rand.Read(hash)
				require.NoError(t, err)
				addr, err = address.NewAddressWitnessPubKeyHash(hash, &chaincfg.RegressionNetParams)
				require.NoError(t, err)
				swap.receiverScript, err = txscript.PayToAddrScript(addr)
				require.NoError(t, err)
				swap.variables["receiver_version"] = daemon.ScriptNum(0)
				swap.variables["receiver_program"] = hex.EncodeToString(hash)
				swap.variables["receiver_script"] = hex.EncodeToString(swap.receiverScript)
			} else {
				addr, err = address.NewAddressTaproot(
					swap.receiverScript[2:], &chaincfg.RegressionNetParams,
				)
				require.NoError(t, err)
			}

			w := registerDelegation(t, d, def.templateID, swap.variables)
			faucet(t, w.Inputs[0].Address, 20_000)
			oneSucceeded(t, d, w.Id)
			mine(t, 1)

			var paid []struct {
				Txid  string `json:"txid"`
				Value int64  `json:"value"`
			}
			require.Eventually(t, func() bool {
				getJSON(t, explorerURL+"/address/"+addr.EncodeAddress()+"/utxo", &paid)
				return len(paid) == 1
			}, 30*time.Second, time.Second, "the receiver was not paid")
			if def.templateID == v2 {
				require.EqualValues(t, 18_000, paid[0].Value)
			} else {
				require.GreaterOrEqual(t, paid[0].Value, int64(18_000))
			}
			var claimTx struct {
				Vin []struct {
					Witness []string `json:"witness"`
				} `json:"vin"`
				Vout []struct {
					ScriptPubKey string `json:"scriptpubkey"`
				} `json:"vout"`
			}
			getJSON(t, explorerURL+"/tx/"+paid[0].Txid, &claimTx)
			require.NotEmpty(t, claimTx.Vout)
			require.Equal(t, hex.EncodeToString(swap.receiverScript), claimTx.Vout[0].ScriptPubKey)
			require.Contains(
				t, claimTx.Vin[0].Witness, hex.EncodeToString(swap.preimage),
				"the claim reveals the preimage",
			)
		})
	}
}

func TestStreamClaim(t *testing.T) {
	t.Skip("arkd v0.9.29 drops the output taptrees of the ark tx it streams")
	d := start(t)
	claim := registerTemplate(t, d, "claim.json")
	registerStream(t, d, claim)

	swap := newSwap(t, d, claim)
	swap.sealTerms(t, d, claim, swap.variables["receiver_program"], 10_000)
	funding := streamFunding(t, d, fundedWallet(t), swap)
	paid := waitForVtxo(t, d, hex.EncodeToString(swap.receiverScript), funding)
	require.EqualValues(t, 10_000, paid.Amount)
	requirePreimage(t, d, paid, swap)
	oneSucceeded(t, d, streamChild(t, d).Id)
}

// a secret sealed to another template is not opened by the stream
func TestStreamClaimRefusesASecretSealedToAnotherTemplate(t *testing.T) {
	t.Skip("arkd v0.9.29 drops the output taptrees of the ark tx it streams")
	d := start(t)
	claim := registerTemplate(t, d, "claim.json")
	registerStream(t, d, claim)
	alice := fundedWallet(t)

	wrong := registerTemplate(t, d, "vhtlc_claim.json")
	swap := newSwap(t, d, wrong)
	swap.sealTerms(t, d, wrong, swap.variables["receiver_program"], 10_000)
	funding := streamFunding(t, d, alice, swap)
	neverSpent(t, d, funding+":0")
	require.Empty(t, vtxosAt(t, d, hex.EncodeToString(swap.receiverScript)), "nothing was paid")

	control := newSwap(t, d, claim)
	control.sealTerms(t, d, claim, control.variables["receiver_program"], 10_000)
	controlFunding := streamFunding(t, d, alice, control)
	paid := waitForVtxo(t, d, hex.EncodeToString(control.receiverScript), controlFunding)
	require.EqualValues(t, 10_000, paid.Amount)
}

// the secret seals the receiver and the least amount with the preimage: a funding short of either
// keeps it
func TestStreamClaimEnforcesTheSealedTerms(t *testing.T) {
	t.Skip("arkd v0.9.29 drops the output taptrees of the ark tx it streams")
	d := start(t)
	claim := registerTemplate(t, d, "claim.json")
	registerStream(t, d, claim)
	alice := fundedWallet(t)

	swap := newSwap(t, d, claim)
	swap.sealTerms(t, d, claim, swap.variables["receiver_program"], 10_000)
	funding := streamFunding(t, d, alice, swap)
	paid := waitForVtxo(t, d, hex.EncodeToString(swap.receiverScript), funding)
	require.EqualValues(t, 10_000, paid.Amount)
	requirePreimage(t, d, paid, swap)

	short, redirected := newSwap(t, d, claim), newSwap(t, d, claim)
	short.sealTerms(t, d, claim, short.variables["receiver_program"], 10_001)
	redirected.sealTerms(t, d, claim, swap.variables["receiver_program"], 10_000)
	neverSpent(t, d, streamFunding(t, d, alice, short)+":0")
	neverSpent(t, d, streamFunding(t, d, alice, redirected)+":0")
}

func TestVHTLCRefundAfterLocktime(t *testing.T) {
	d := start(t)
	refund := registerTemplate(t, d, "vhtlc_refund.json")
	swap := newSwap(t, d, refund)
	// arkd compares a timestamp with the median time past, which an idle regtest leaves far behind
	// the clock
	swap.variables["refund_locktime"] = daemon.ScriptNum(medianTime(t))

	w := registerDelegation(t, d, refund, swap.variables)
	alice := fundedWallet(t)
	funding, err := alice.SendOffChain(
		t.Context(), []clientlib.Receiver{{To: w.Inputs[0].Address, Amount: 10_000}},
	)
	require.NoError(t, err)

	sender, err := hex.DecodeString(swap.variables["sender_program"])
	require.NoError(t, err)
	paid := waitForVtxo(t, d, hex.EncodeToString(append([]byte{0x51, 0x20}, sender...)), funding)
	require.EqualValues(t, 10_000, paid.Amount)
	oneSucceeded(t, d, w.Id)
}

type swap struct {
	variables      map[string]string
	receiverScript []byte
	preimage       []byte
}

func newSwap(t *testing.T, d executor, templateID string) swap {
	t.Helper()
	preimage := make([]byte, 32)
	_, err := rand.Read(preimage)
	require.NoError(t, err)
	sender, receiver := pubKey(t), pubKey(t)
	program := schnorr.SerializePubKey(receiver)
	return swap{
		variables: map[string]string{
			"sender":                  hex.EncodeToString(sender.SerializeCompressed()),
			"receiver":                hex.EncodeToString(receiver.SerializeCompressed()),
			"refund_locktime":         daemon.ScriptNum(time.Now().Add(24 * time.Hour).Unix()),
			"unilateral_claim_delay":  daemon.ScriptNum(1<<22 | 2),
			"unilateral_refund_delay": daemon.ScriptNum(1<<22 | 3),
			"unilateral_refund_without_receiver_delay": daemon.ScriptNum(1<<22 | 4),
			"receiver_program":                         hex.EncodeToString(program),
			"sender_program": hex.EncodeToString(
				schnorr.SerializePubKey(sender),
			),
			"preimage": seal(t, d, templateID, preimage),
		},
		receiverScript: append([]byte{0x51, 0x20}, program...),
		preimage:       preimage,
	}
}

type compiledDefault struct{ compiler, templateID string }

func defaultTemplates(t *testing.T, name string) []compiledDefault {
	t.Helper()
	return []compiledDefault{
		{compiler: "arkadec 0.3", templateID: defaultTemplate(t, name)},
		{compiler: "arkadec 0.2", templateID: documentID(t, templates.Compiler02Templates[name])},
	}
}

func defaultTemplate(t *testing.T, name string) string {
	t.Helper()
	return documentID(t, templates.Templates[name])
}

func documentID(t *testing.T, document []byte) string {
	t.Helper()
	doc, err := template.Decode(document)
	require.NoError(t, err)
	return doc.ID()
}

func newHTLC(t *testing.T, d executor, templateID string) swap {
	t.Helper()
	preimage := make([]byte, 32)
	_, err := rand.Read(preimage)
	require.NoError(t, err)
	sender, receiver := pubKey(t), pubKey(t)
	program := schnorr.SerializePubKey(receiver)
	return swap{
		variables: map[string]string{
			"sender":             hex.EncodeToString(sender.SerializeCompressed()),
			"receiver":           hex.EncodeToString(receiver.SerializeCompressed()),
			"preimage":           seal(t, d, templateID, preimage),
			"refund_locktime":    daemon.ScriptNum(time.Now().Add(24 * time.Hour).Unix()),
			"claim_delay":        daemon.ScriptNum(1<<22 | 2),
			"joint_refund_delay": daemon.ScriptNum(1<<22 | 2),
			"solo_refund_delay":  daemon.ScriptNum(1<<22 | 4),
			"receiver_program":   hex.EncodeToString(program),
			"sender_program":     hex.EncodeToString(schnorr.SerializePubKey(sender)),
			"min_claim_sat":      daemon.ScriptNum(10_000),
			"claim_fee_cap_sat":  daemon.ScriptNum(0),
			"asset_txid":         hex.EncodeToString(make([]byte, 32)),
			"asset_gidx":         daemon.ScriptNum(0),
			"min_asset_amount":   daemon.ScriptNum(0),
		},
		receiverScript: append([]byte{0x51, 0x20}, program...),
		preimage:       preimage,
	}
}

func (s swap) holds(t *testing.T, asset clientlib.Asset) {
	t.Helper()
	id, err := hex.DecodeString(asset.AssetId)
	require.NoError(t, err)
	// OP_INSPECTOUTASSETLOOKUP reads the txid in the reverse of the asset id's byte order
	txid := slices.Clone(id[:32])
	slices.Reverse(txid)
	s.variables["asset_txid"] = hex.EncodeToString(txid)
	s.variables["asset_gidx"] = daemon.ScriptNum(int64(binary.LittleEndian.Uint16(id[32:])))
	s.variables["min_asset_amount"] = daemon.ScriptNum(int64(asset.Amount))
}

func seal(t *testing.T, d executor, templateID string, plaintext []byte) string {
	t.Helper()
	info, err := d.client.GetInfo(t.Context(), &executorv1.GetInfoRequest{})
	require.NoError(t, err)
	ciphertext, err := ecies.Encrypt(parseKey(t, info.SealingPubkey), plaintext, templateID)
	require.NoError(t, err)
	return hex.EncodeToString(ciphertext)
}

func (s swap) sealTerms(t *testing.T, d executor, templateID, program string, least int64) {
	t.Helper()
	terms, err := hex.DecodeString(program + daemon.ScriptNum(least))
	require.NoError(t, err)
	s.variables["preimage"] = seal(t, d, templateID, slices.Concat(s.preimage, terms))
}

func swapClaim(t *testing.T, d executor, doc []byte) (clientlib.Vtxo, time.Duration) {
	t.Helper()
	claim := registerDocument(t, d, doc)
	swap := newSwap(t, d, claim)

	w := registerDelegation(t, d, claim, swap.variables)
	alice := fundedWallet(t)
	funding, err := alice.SendOffChain(
		t.Context(), []clientlib.Receiver{{To: w.Inputs[0].Address, Amount: 10_000}},
	)
	require.NoError(t, err)
	sent := time.Now()
	paid := waitForVtxo(t, d, hex.EncodeToString(swap.receiverScript), funding)
	took := time.Since(sent)
	oneSucceeded(t, d, w.Id)
	return paid, took
}

func streamFunding(t *testing.T, d executor, alice testWallet, swap swap) string {
	t.Helper()
	addr, pkScript, tree := swapOutput(t, d, swap)
	info, err := d.client.GetInfo(t.Context(), &executorv1.GetInfoRequest{})
	require.NoError(t, err)
	key, err := hex.DecodeString(info.SealingPubkey)
	require.NoError(t, err)
	program, err := hex.DecodeString(swap.variables["receiver_program"])
	require.NoError(t, err)
	ciphertext, err := hex.DecodeString(swap.variables["preimage"])
	require.NoError(t, err)
	funding, err := alice.SendOffChain(
		t.Context(),
		[]clientlib.Receiver{{To: addr, Amount: 10_000}},
		offchaintx.WithExtraPacket(
			packets.Raw(4, daemon.TLV(ciphertext, daemon.EnforcePayTo(t, program), key)),
		),
		offchaintx.WithTxOutsTaprootTree(map[string][]byte{hex.EncodeToString(pkScript): tree}),
	)
	require.NoError(t, err)
	return funding
}

func registerStream(t *testing.T, d executor, templateID string) {
	t.Helper()
	resp, err := d.admin.RegisterStream(
		t.Context(), &executorv1.RegisterStreamRequest{TemplateId: templateID},
	)
	require.NoError(t, err)
	require.Equal(t, "active", resp.Stream.Status)
}

func streamChild(t *testing.T, d executor) *executorv1.Delegation {
	t.Helper()
	var child *executorv1.Delegation
	require.Eventually(t, func() bool {
		resp, err := d.admin.ListDelegations(
			t.Context(), &executorv1.ListDelegationsRequest{Limit: 1000},
		)
		if err != nil {
			return false
		}
		var spawned []*executorv1.Delegation
		for _, s := range resp.Delegations {
			if s.Delegation.StreamId != 0 {
				spawned = append(spawned, s.Delegation)
			}
		}
		if len(spawned) != 1 {
			return false
		}
		child = spawned[0]
		return true
	}, time.Minute, time.Second, "no single delegation spawned")
	return child
}

func requirePreimage(t *testing.T, d executor, paid clientlib.Vtxo, swap swap) {
	t.Helper()
	claimTx, err := d.indexer.GetVirtualTxs(t.Context(), []string{paid.Txid})
	require.NoError(t, err)
	require.Len(t, claimTx.Txs, 1)
	raw, err := base64.StdEncoding.DecodeString(claimTx.Txs[0])
	require.NoError(t, err)
	require.True(t, bytes.Contains(raw, swap.preimage), "the claim reveals the preimage")
}

func oneSucceeded(t *testing.T, d executor, id int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		return len(succeededOf(t, d, id)) == 1
	}, time.Minute, time.Second, "delegation %d has not one succeeded attempt", id)
}

func succeededOf(t *testing.T, d executor, id int64) []*executorv1.Attempt {
	t.Helper()
	return slices.DeleteFunc(
		attemptsOf(t, d, id), func(a *executorv1.Attempt) bool { return a.Status != "succeeded" },
	)
}

// swapOutput is the Ark address of swap, its script and its BIP-371 tree, derived as a funder does.
func swapOutput(t *testing.T, d executor, swap swap) (string, []byte, []byte) {
	t.Helper()
	keys := keysOf(t, d)
	inst := instantiate(
		t, "vhtlc_claim.json", keys, swap.variables,
		func([]byte) ([]byte, error) { return swap.preimage, nil },
	)
	tree, err := txutils.TapTree(inst.Tapscripts(0)).Encode()
	require.NoError(t, err)
	tapKey, err := schnorr.ParsePubKey(inst.PkScript(0)[2:])
	require.NoError(t, err)
	addr, err := (&arklib.Address{HRP: arklib.BitcoinRegTest.Addr, Signer: keys.Operator, VtxoTapKey: tapKey}).EncodeV0()
	require.NoError(t, err)
	return addr, inst.PkScript(0), tree
}

func medianTime(t *testing.T) int64 {
	t.Helper()
	var blocks []struct {
		MedianTime int64 `json:"mediantime"`
	}
	getJSON(t, explorerURL+"/blocks", &blocks)
	require.NotEmpty(t, blocks)
	return blocks[0].MedianTime
}
