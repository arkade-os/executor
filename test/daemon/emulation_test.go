package daemon

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/arkade-os/arkd/pkg/ark-lib/script"
	"github.com/arkade-os/executor/internal/config"
	"github.com/arkade-os/executor/internal/infrastructure/arkd"
	tpl "github.com/arkade-os/executor/pkg/template"
	"github.com/arkade-os/executor/templates"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/stretchr/testify/require"
)

func TestBothEmulatorsServeOneDaemon(t *testing.T) {
	d := Start(t, WithSessions(time.Second, 128), WithDefaultTemplates)
	require.Equal(
		t, len(templates.Artifacts)+len(templates.EmulatorArtifacts),
		tableRows(t, d, "artifacts"),
	)
	standalone := renewalDelegation(
		t, d, registerDoc(t, d, templates.EmulatorTemplates["renew.json"]), 1024, 1000,
	)
	signerOnly := renewalDelegation(
		t, d, registerDoc(t, d, templates.Templates["renew.json"]), 1024, 1000,
	)
	require.Len(t, renewKeys(t, standalone), 2, "arkd's key next to the emulator's tweaked key")
	require.Len(t, renewKeys(t, signerOnly), 1, "arkd's tweaked key alone")
	require.False(t, renewKeys(t, signerOnly)[0].IsEqual(d.Operator))

	expiry := time.Now().Add(500 * time.Second)
	d.Arkd.FundAged(signerOnly.Inputs[0].Script, 10_000, time.Hour, expiry)
	waitAttempts(t, d, signerOnly.ID, 1, "succeeded")
	require.Zero(t, d.Emu.Intents, "arkd signs the leaf naming its tweaked key")
	require.Zero(t, d.Emu.Finalizations)

	d.Arkd.FundAged(standalone.Inputs[0].Script, 10_000, time.Hour, expiry)
	waitAttempts(t, d, standalone.ID, 1, "succeeded")
	require.Equal(t, 1, d.Emu.Intents, "the emulator signs the leaf naming its tweaked key")
	require.Equal(t, 1, d.Emu.Finalizations)
}

func TestArkdFinalizesTheOffchainSpendOfItsTweakedKey(t *testing.T) {
	d := Start(t, WithSealingKey)
	templateID := registerDoc(t, d, EmulatedByArkd(fixture(t, "vhtlc_claim.json")))
	w := registerDelegationWith(t, d, templateID, newSwap(t, d, templateID).variables)

	outpoint := d.Arkd.Fund(w.Inputs[0].Script, 10_000, time.Now().Add(time.Hour))
	var attempts []attempt
	require.Eventually(t, func() bool {
		attempts = listAttempts(t, d, w.ID)
		return len(attempts) == 1 && attempts[0].Status == "submitted" &&
			len(d.Arkd.finalized()) == 1
	}, 5*time.Second, 50*time.Millisecond)
	require.Equal(t, []string{outpoint}, attempts[0].Coins)
	require.Empty(t, attempts[0].Error)
	require.Equal(t, []string{attempts[0].Txid}, d.Arkd.submitted())
	require.Equal(t, d.Arkd.submitted(), d.Arkd.finalized())
	require.Zero(t, d.Emu.Signed)
}

func TestDefaultHTLCClaimPaysTheReceiver(t *testing.T) {
	d := Start(t, WithSealingKey, WithDefaultTemplates, WithoutEmulator)
	templateID := defaultTemplate(t, "htlc.json")
	sw := newHTLC(t, d, templateID)
	w := registerDelegationWith(t, d, templateID, sw.variables)

	outpoint := d.Arkd.Fund(w.Inputs[0].Script, 10_000, time.Now().Add(time.Hour))
	var attempts []attempt
	require.Eventually(t, func() bool {
		attempts = listAttempts(t, d, w.ID)
		return len(attempts) == 1 && attempts[0].Status == "submitted" &&
			len(d.Arkd.finalized()) == 1
	}, 5*time.Second, 50*time.Millisecond)
	a := attempts[0]
	require.Equal(t, "virtual", a.Kind)
	require.Equal(t, []string{outpoint}, a.Coins)
	require.Empty(t, a.Error)
	require.Equal(t, []string{a.Txid}, d.Arkd.finalized())

	var raw []byte
	require.NoError(
		t,
		d.DB.QueryRowContext(t.Context(), "SELECT decode(txs->0->>'raw', 'base64') FROM attempts").
			Scan(&raw),
	)
	ptx, err := psbt.NewFromRawBytes(bytes.NewReader(raw), false)
	require.NoError(t, err)
	require.Equal(t, sw.receiverScript, ptx.UnsignedTx.TxOut[0].PkScript)
	require.Equal(t, int64(10_000), ptx.UnsignedTx.TxOut[0].Value)
	require.True(t, bytes.Contains(raw, sw.preimage), "the claim reveals the preimage")

	d.Arkd.Spend(outpoint, a.Txid)
	waitAttempts(t, d, w.ID, 1, "succeeded")
	require.Zero(t, failures(t, d, templateID))
}

func TestDefaultHTLCClaimSkipsACoinBelowTheLeastAmount(t *testing.T) {
	d := Start(
		t, WithSealingKey, WithDefaultTemplates, WithoutEmulator, WithTemplateMaxFailures(1),
		WithRetryDelay(100*time.Millisecond),
	)
	templateID := defaultTemplate(t, "htlc.json")
	sw := newHTLC(t, d, templateID)
	w := registerDelegationWith(t, d, templateID, sw.variables)

	d.Arkd.Fund(w.Inputs[0].Script, 9_999, time.Now().Add(time.Hour))
	require.Eventually(
		t, func() bool { return len(listAttempts(t, d, w.ID)) > 1 }, 5*time.Second,
		50*time.Millisecond, "the template refuses the coin, time after time",
	)
	require.Empty(t, d.Arkd.submitted(), "no claim was built")
	require.Equal(
		t, "active", getTemplate(t, d, templateID).Status,
		"a coin funded short is not the template's failure",
	)

	funded := d.Arkd.Fund(w.Inputs[0].Script, 10_000, time.Now().Add(time.Hour))
	claimed := waitAttempts(t, d, w.ID, 1, "submitted")
	require.Equal(t, []string{funded}, claimed[0].Coins)
	require.Equal(t, []string{claimed[0].Txid}, d.Arkd.finalized())
}

func TestDefaultHTLCClaimSkipsACoinWithoutTheAsset(t *testing.T) {
	d := Start(
		t, WithSealingKey, WithDefaultTemplates, WithoutEmulator, WithTemplateMaxFailures(1),
		WithRetryDelay(100*time.Millisecond),
	)
	templateID := defaultTemplate(t, "htlc.json")
	sw := newHTLC(t, d, templateID)
	sw.variables["asset_txid"] = hex.EncodeToString(bytes.Repeat([]byte{9}, 32))
	sw.variables["min_asset_amount"] = ScriptNum(21)
	w := registerDelegationWith(t, d, templateID, sw.variables)

	d.Arkd.Fund(w.Inputs[0].Script, 10_000, time.Now().Add(time.Hour))
	require.Eventually(
		t, func() bool { return len(listAttempts(t, d, w.ID)) > 1 }, 5*time.Second,
		50*time.Millisecond, "the template refuses the coin, time after time",
	)
	require.Empty(t, d.Arkd.submitted(), "no claim was built")
	require.Equal(
		t, "active", getTemplate(t, d, templateID).Status,
		"a coin funded without the asset is not the template's failure",
	)
}

func TestDefaultOnchainHTLCClaimPaysTheReceiver(t *testing.T) {
	d := Start(t, WithSealingKey, WithDefaultTemplates, WithoutEmulator)
	templateID := defaultTemplate(t, "htlc_onchain.json")
	sw := newHTLC(t, d, templateID)
	sw.variables["min_claim_sat"] = ScriptNum(9_000)
	sw.variables["claim_fee_cap_sat"] = ScriptNum(1_000)
	w := registerDelegationWith(t, d, templateID, sw.variables)

	outpoint := d.Chain.Fund(w.Inputs[0].Script, 10_000)
	d.Chain.Mine(1)
	attempts := waitAttempts(t, d, w.ID, 1, "succeeded")
	require.Equal(t, "onchain", attempts[0].Kind)
	require.Equal(t, []string{outpoint}, attempts[0].Coins)
	require.Empty(t, attempts[0].Error)

	txs := d.Chain.Broadcasts()
	require.Len(t, txs, 1, "arkd broadcasts, the daemon does not broadcast again")
	require.Equal(t, txs[0].TxHash().String(), attempts[0].Txid)
	require.Equal(t, outpoint, txs[0].TxIn[0].PreviousOutPoint.String())
	require.Equal(t, sw.receiverScript, txs[0].TxOut[0].PkScript)
	require.GreaterOrEqual(t, txs[0].TxOut[0].Value, int64(9_000), "the fee stays under its cap")
	require.Zero(t, failures(t, d, templateID))
}

func TestDefaultOnchainHTLCClaimSkipsACoinThatCannotPayTheFee(t *testing.T) {
	d := Start(
		t, WithSealingKey, WithDefaultTemplates, WithoutEmulator, WithTemplateMaxFailures(1),
		WithRetryDelay(100*time.Millisecond),
	)
	templateID := defaultTemplate(t, "htlc_onchain.json")
	sw := newHTLC(t, d, templateID)
	sw.variables["claim_fee_cap_sat"] = ScriptNum(1_000)
	w := registerDelegationWith(t, d, templateID, sw.variables)

	d.Chain.Fund(w.Inputs[0].Script, 10_000)
	d.Chain.Mine(1)
	require.Eventually(
		t, func() bool { return len(listAttempts(t, d, w.ID)) > 1 }, 5*time.Second,
		50*time.Millisecond, "the template refuses the coin, time after time",
	)
	require.Empty(t, d.Chain.Broadcasts(), "no claim was built")
	require.Equal(
		t, "active", getTemplate(t, d, templateID).Status,
		"a coin funded short is not the template's failure",
	)

	funded := d.Chain.Fund(w.Inputs[0].Script, 11_000)
	d.Chain.Mine(1)
	claimed := waitAttempts(t, d, w.ID, 1, "succeeded")
	require.Equal(t, []string{funded}, claimed[0].Coins)
	txs := d.Chain.Broadcasts()
	require.Len(t, txs, 1)
	require.GreaterOrEqual(t, txs[0].TxOut[0].Value, int64(10_000))
}

func TestArkdBroadcastsTheOnchainSpendOfItsTweakedKey(t *testing.T) {
	d := Start(t)
	doc, err := os.ReadFile("../../internal/core/domain/execution/testdata/onchain_arkade.json")
	require.NoError(t, err)
	templateID := registerDoc(t, d, EmulatedByArkd(doc))
	w := registerDelegationWith(t, d, templateID, nil)

	outpoint := d.Chain.Fund(w.Inputs[0].Script, 10_000)
	d.Chain.Mine(1)
	attempts := waitAttempts(t, d, w.ID, 1, "succeeded")
	require.Equal(t, []string{outpoint}, attempts[0].Coins)
	require.Empty(t, attempts[0].Error)
	require.Zero(t, d.Emu.Signed)

	txs := d.Chain.Broadcasts()
	require.Len(t, txs, 1, "arkd broadcasts, the daemon does not broadcast again")
	require.Equal(t, txs[0].TxHash().String(), attempts[0].Txid)
	require.Equal(t, outpoint, txs[0].TxIn[0].PreviousOutPoint.String())
	require.Zero(t, failures(t, d, templateID))
}

func TestWithoutAnEmulatorOnlyArkdsTemplatesAreServed(t *testing.T) {
	d := Start(t, WithSessions(time.Second, 128), WithDefaultTemplates, WithoutEmulator)
	require.Equal(t, len(templates.Templates), tableRows(t, d, "templates"))
	code, body := get(t, d.RestURL+"/v1/info")
	require.Equal(t, http.StatusOK, code, string(body))
	var info struct {
		EmulatorPubkey string `json:"emulatorPubkey"`
	}
	require.NoError(t, json.Unmarshal(body, &info))
	require.Empty(t, info.EmulatorPubkey)

	for _, doc := range templates.EmulatorArtifacts {
		code, body := post(t, d.AdminURL+"/v1/artifact", map[string]string{"document": string(doc)})
		require.Equal(t, http.StatusOK, code, string(body))
	}
	code, body = post(t, d.RestURL+"/v1/delegation", map[string]any{
		"templateId": registerDoc(t, d, templates.EmulatorTemplates["renew.json"]),
		"variables":  renewalVariables(t),
	})
	require.Equal(t, http.StatusBadRequest, code, string(body))
	require.Contains(t, string(body), "missing emulator key")

	w := renewalDelegation(t, d, registerDoc(t, d, templates.Templates["renew.json"]), 1024, 1000)
	d.Arkd.FundAged(w.Inputs[0].Script, 10_000, time.Hour, time.Now().Add(500*time.Second))
	waitAttempts(t, d, w.ID, 1, "succeeded")
}

func TestStandaloneEmulatorSigningWithTheSignerKeyIsRefused(t *testing.T) {
	dsn := DatabaseURL()
	ResetDatabase(t, dsn)
	standin := newArk()
	cfg := config.Default()
	cfg.DatabaseURL, cfg.Port, cfg.AdminPort = dsn, FreePort(t), FreePort(t)
	cfg.DefaultTemplates, cfg.BatchCosignerKey, cfg.Chain = false, newKey(4), newChain()
	cfg.Ark, cfg.Indexer = standin, arkd.NewIndexer(standin, standin)
	cfg.Emulator = &emulator{signer: standin.operator.PubKey(), key: standin.operator, ark: standin}

	_, err := config.NewDaemon(t.Context(), cfg)
	require.ErrorContains(t, err, "signs with arkd's signer key")
}

func renewKeys(t *testing.T, w delegation) []*btcec.PublicKey {
	t.Helper()
	owner, err := hex.DecodeString(w.Variables["owner"])
	require.NoError(t, err)
	for _, leaf := range w.Inputs[0].Tapscripts {
		raw, err := hex.DecodeString(leaf)
		require.NoError(t, err)
		closure, err := script.DecodeClosure(raw)
		require.NoError(t, err)
		multisig, ok := closure.(*script.MultisigClosure)
		if ok && !bytes.Contains(raw, owner[1:]) {
			return multisig.PubKeys
		}
	}
	require.Fail(t, "no renew leaf")
	return nil
}

func defaultTemplate(t *testing.T, name string) string {
	t.Helper()
	doc, err := tpl.Decode(templates.Templates[name])
	require.NoError(t, err)
	return doc.ID()
}

func newHTLC(t *testing.T, d *Daemon, templateID string) swap {
	t.Helper()
	preimage := make([]byte, 32)
	_, err := rand.Read(preimage)
	require.NoError(t, err)
	sender, receiver := newKey(11).PubKey(), newKey(12).PubKey()
	program := schnorr.SerializePubKey(receiver)
	return swap{
		variables: map[string]string{
			"sender":             hex.EncodeToString(sender.SerializeCompressed()),
			"receiver":           hex.EncodeToString(receiver.SerializeCompressed()),
			"preimage":           seal(t, d, preimage, templateID),
			"refund_locktime":    ScriptNum(time.Now().Add(24 * time.Hour).Unix()),
			"claim_delay":        ScriptNum(1<<22 | 2),
			"joint_refund_delay": ScriptNum(1<<22 | 2),
			"solo_refund_delay":  ScriptNum(1<<22 | 4),
			"receiver_program":   hex.EncodeToString(program),
			"sender_program":     hex.EncodeToString(schnorr.SerializePubKey(sender)),
			"min_claim_sat":      ScriptNum(10_000),
			"claim_fee_cap_sat":  ScriptNum(0),
			"asset_txid":         hex.EncodeToString(make([]byte, 32)),
			"asset_gidx":         ScriptNum(0),
			"min_asset_amount":   ScriptNum(0),
		},
		receiverScript: append([]byte{0x51, 0x20}, program...),
		preimage:       preimage,
	}
}
