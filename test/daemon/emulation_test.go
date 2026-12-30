package daemon

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"testing"
	"time"

	"github.com/arkade-os/arkd/pkg/ark-lib/script"
	tpl "github.com/arkade-os/executor/pkg/template"
	"github.com/arkade-os/executor/templates"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/stretchr/testify/require"
)

func TestDefaultHTLCClaimPaysTheReceiver(t *testing.T) {
	d := Start(t, WithSealingKey, WithDefaultTemplates)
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
		t, WithSealingKey, WithDefaultTemplates, WithTemplateMaxFailures(1),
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
		t, WithSealingKey, WithDefaultTemplates, WithTemplateMaxFailures(1),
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
	d := Start(t, WithSealingKey, WithDefaultTemplates)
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

func TestRegisteredOnchainHTLCClaimRequiresExactFunding(t *testing.T) {
	d := Start(
		t, WithSealingKey, WithTemplateMaxFailures(1),
		WithRetryDelay(100*time.Millisecond),
	)
	artifact := fixture(t, "artifacts/unified-htlc-v2.json")
	code, body := post(
		t, d.AdminURL+"/v1/artifact", map[string]string{"document": string(artifact)},
	)
	require.Equal(t, http.StatusOK, code, string(body))
	templateID := registerDoc(t, d, fixture(t, "htlc_onchain_v2.json"))
	registered := getTemplate(t, d, templateID)
	require.Equal(t, []string{decodeArtifact(t, body).ID}, registered.ArtifactIDs)
	sw := newHTLC(t, d, templateID)
	program := bytes.Repeat([]byte{7}, 20)
	receiver := append([]byte{0, 20}, program...)
	sw.variables["receiver_version"] = ScriptNum(0)
	sw.variables["receiver_program"] = hex.EncodeToString(program)
	sw.variables["receiver_script"] = hex.EncodeToString(receiver)
	sw.variables["claim_fee_cap_sat"] = ScriptNum(1_000)
	w := registerDelegationWith(t, d, templateID, sw.variables)

	d.Chain.Fund(w.Inputs[0].Script, 11_001)
	d.Chain.Mine(1)
	attempts := waitAttempts(t, d, w.ID, 2, "failed")
	require.Contains(t, attempts[0].Error, "ineligible")
	require.Empty(t, d.Chain.Broadcasts())
	require.Equal(t, "active", getTemplate(t, d, templateID).Status)

	funded := d.Chain.Fund(w.Inputs[0].Script, 11_000)
	d.Chain.Mine(1)
	claimed := waitAttempts(t, d, w.ID, 1, "succeeded")
	require.Equal(t, []string{funded}, claimed[0].Coins)
	txs := d.Chain.Broadcasts()
	require.Len(t, txs, 1)
	require.Equal(t, receiver, txs[0].TxOut[0].PkScript)
	require.EqualValues(t, 10_000, txs[0].TxOut[0].Value)
}

func TestDefaultOnchainHTLCClaimSkipsACoinThatCannotPayTheFee(t *testing.T) {
	d := Start(
		t, WithSealingKey, WithDefaultTemplates, WithTemplateMaxFailures(1),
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

func TestDefaultRenewalsOfBothCompilersShareOneAddress(t *testing.T) {
	d := Start(t, WithSessions(time.Second, 128))
	for _, doc := range templates.Compiler02Artifacts {
		code, body := post(t, d.AdminURL+"/v1/artifact", map[string]string{"document": string(doc)})
		require.Equal(t, http.StatusOK, code, string(body))
	}
	formerID := registerDoc(t, d, templates.Compiler02Templates["renew.json"])
	former := renewalDelegation(t, d, formerID, 1024, 1000)

	d = d.Restart(t, WithSessions(time.Second, 128), WithDefaultTemplates)
	require.Equal(
		t, len(templates.Templates)+len(templates.Compiler02Templates),
		tableRows(t, d, "templates"),
	)
	currentID := defaultTemplate(t, "renew.json")
	current := registerDelegationWith(t, d, currentID, former.Variables)
	require.NotEqual(t, former.ID, current.ID)
	require.Equal(t, former.Inputs[0].Script, current.Inputs[0].Script)

	d.Arkd.FundAged(former.Inputs[0].Script, 10_000, time.Hour, time.Now().Add(500*time.Second))
	waitAttempts(t, d, former.ID, 1, "succeeded")
	require.Empty(t, listAttempts(t, d, current.ID), "one delegation renews the coin")
	require.Zero(t, failures(t, d, formerID))
	require.Zero(t, failures(t, d, currentID))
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
