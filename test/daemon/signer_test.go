package daemon

import (
	"net/http"
	"os"
	"testing"
	"time"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	tpl "github.com/arkade-os/executor/pkg/template"
	"github.com/arkade-os/executor/templates"
	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
)

func TestArkdRenewsTheContractsOfTheRetiredEmulator(t *testing.T) {
	d := Start(t, WithSessions(time.Second, 128), WithDefaultTemplates)
	for _, doc := range templates.EmulatorArtifacts {
		code, body := post(t, d.AdminURL+"/v1/artifact", map[string]string{"document": string(doc)})
		require.Equal(t, http.StatusOK, code, string(body))
	}
	doc := templates.EmulatorTemplates["renew.json"]
	templateID := registerDoc(t, d, doc)
	variables := renewalVariables(t)
	registration := map[string]any{"templateId": templateID, "variables": variables}

	code, body := post(t, d.RestURL+"/v1/delegation", registration)
	require.Equal(t, http.StatusBadRequest, code, string(body))
	require.Contains(t, string(body), "retired emulator", "no new contract without its addresses")

	registration["addresses"] = retiredAddresses(t, d, doc, variables)
	code, body = post(t, d.RestURL+"/v1/delegation", registration)
	require.Equal(t, http.StatusOK, code, string(body))
	w := decodeDelegation(t, body)
	require.Len(t, renewKeys(t, w), 2, "arkd's key next to the emulator's tweaked key")
	require.True(t, addressSigner(t, w).IsEqual(d.Operator))

	d.Arkd.FundAged(w.Inputs[0].Script, 10_000, time.Hour, time.Now().Add(500*time.Second))
	waitAttempts(t, d, w.ID, 1, "succeeded")
	require.Zero(t, failures(t, d, templateID))

	code, body = post(t, d.RestURL+"/v1/delegation", registration)
	require.Equal(t, http.StatusOK, code, string(body))
	require.Equal(t, w.ID, decodeDelegation(t, body).ID)
	require.Equal(t, 1, tableRows(t, d, "delegations"))
}

func TestDelegationsOutliveARotationOfArkdsSignerKey(t *testing.T) {
	d := Start(t, WithSessions(time.Second, 128), WithDefaultTemplates)
	templateID := defaultTemplate(t, "renew.json")
	rotatedAway := d.Operator
	old := renewalDelegation(t, d, templateID, 1024, 1000)

	d.Arkd.Rotate(newKey(5), time.Now().Add(time.Hour))
	d = d.Restart(t, WithDefaultTemplates)
	require.False(t, d.Operator.IsEqual(rotatedAway))

	d.Arkd.FundAged(old.Inputs[0].Script, 10_000, time.Hour, time.Now().Add(500*time.Second))
	waitAttempts(t, d, old.ID, 1, "succeeded")
	require.Zero(t, failures(t, d, templateID))

	registration := map[string]any{"templateId": templateID, "variables": old.Variables}
	code, body := post(t, d.RestURL+"/v1/delegation", registration)
	require.Equal(t, http.StatusOK, code, string(body))
	current := decodeDelegation(t, body)
	require.NotEqual(t, old.ID, current.ID)
	require.Equal(t, old.Fingerprint, current.Fingerprint)
	require.Equal(t, "active", current.Status)
	require.True(t, addressSigner(t, old).IsEqual(rotatedAway))
	require.True(t, addressSigner(t, current).IsEqual(d.Operator))

	for _, registered := range []delegation{old, current} {
		registration["addresses"] = []string{registered.Inputs[0].Address}
		code, body = post(t, d.RestURL+"/v1/delegation", registration)
		require.Equal(t, http.StatusOK, code, string(body))
		require.Equal(t, registered.ID, decodeDelegation(t, body).ID)
	}
	require.Equal(t, 2, tableRows(t, d, "delegations"))

	d.Arkd.FundAged(current.Inputs[0].Script, 10_000, time.Hour, time.Now().Add(500*time.Second))
	waitAttempts(t, d, current.ID, 1, "succeeded")
}

func TestSignerKeyPastItsCutoffIsNoLongerServed(t *testing.T) {
	d := Start(
		t, WithSessions(time.Second, 128), WithDefaultTemplates, WithTemplateMaxFailures(1),
	)
	templateID := defaultTemplate(t, "renew.json")
	old := renewalDelegation(t, d, templateID, 1024, 1000)

	d.Arkd.Rotate(newKey(5), time.Now().Add(-time.Minute))
	d = d.Restart(t, WithDefaultTemplates, WithTemplateMaxFailures(1))

	d.Arkd.FundAged(old.Inputs[0].Script, 10_000, time.Hour, time.Now().Add(500*time.Second))
	waitCoins(t, d, old.ID, 1)
	require.Never(
		t, func() bool { return rows(d, "attempts") > 0 }, 3*time.Second, 100*time.Millisecond,
		"arkd refuses the key in a batch",
	)
	require.Zero(t, d.Arkd.Registered())
	require.Equal(
		t, "active", getTemplate(t, d, templateID).Status,
		"a key arkd deprecated is not the template's failure",
	)
	require.Zero(t, failures(t, d, templateID))

	registration := map[string]any{
		"templateId": templateID, "variables": old.Variables,
		"addresses": []string{old.Inputs[0].Address},
	}
	code, body := post(t, d.RestURL+"/v1/delegation", registration)
	require.Equal(t, http.StatusPreconditionFailed, code, string(body))
	require.Contains(t, string(body), "past its cutoff")

	delete(registration, "addresses")
	code, body = post(t, d.RestURL+"/v1/delegation", registration)
	require.Equal(t, http.StatusOK, code, string(body))
	current := decodeDelegation(t, body)
	require.True(t, addressSigner(t, current).IsEqual(d.Operator))
	d.Arkd.FundAged(current.Inputs[0].Script, 10_000, time.Hour, time.Now().Add(500*time.Second))
	waitAttempts(t, d, current.ID, 1, "succeeded")
}

func TestStreamSpawnsNothingUnderAnEmulatorKeyArkdNoLongerServes(t *testing.T) {
	tests := []struct {
		name   string
		retire func(*Daemon)
	}{
		{
			name: "past its cutoff",
			retire: func(d *Daemon) {
				d.Arkd.Deprecate(retiredEmulator, time.Now().Add(-time.Minute))
			},
		},
		{name: "dropped by the signer", retire: func(d *Daemon) { d.Arkd.Forget(retiredEmulator) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Start(t, WithSealingKey)
			sw := newSwap(t, d, startClaimStream(t, d))
			_, funding := fundingTx(t, d, sw, 10_000)

			tt.retire(d)
			d = d.Restart(t, WithSealingKey)
			waitStreaming(t, d)
			d.Arkd.Stream(funding)

			require.Never(
				t, func() bool { return rows(d, "delegations") > 0 }, 2*time.Second,
				100*time.Millisecond,
			)
		})
	}
}

func TestOnchainContractIsServedPastTheCutoffOfItsSignerKey(t *testing.T) {
	d := Start(t)
	doc, err := os.ReadFile("../../internal/core/domain/execution/testdata/onchain_arkade.json")
	require.NoError(t, err)
	templateID := registerDoc(t, d, doc)
	addresses := retiredAddresses(t, d, doc, nil)
	w := registerDelegationWith(t, d, templateID, nil, addresses...)
	require.True(t, w.Inputs[0].Onchain)

	d.Arkd.Deprecate(retiredEmulator, time.Now().Add(-time.Minute))
	d = d.Restart(t)

	outpoint := d.Chain.Fund(w.Inputs[0].Script, 10_000)
	d.Chain.Mine(1)
	attempts := waitAttempts(t, d, w.ID, 1, "succeeded")
	require.Equal(t, []string{outpoint}, attempts[0].Coins)
	require.Empty(t, attempts[0].Error)
	require.Equal(t, []string{attempts[0].Txid}, d.Arkd.cosigned())

	again := registerDelegationWith(t, d, templateID, nil, addresses...)
	require.Equal(t, w.ID, again.ID)
}

func addressSigner(t *testing.T, w delegation) *btcec.PublicKey {
	t.Helper()
	decoded, err := arklib.DecodeAddressV0(w.Inputs[0].Address)
	require.NoError(t, err)
	return decoded.Signer
}

func retiredAddresses(
	t *testing.T, d *Daemon, doc []byte, variables map[string]string,
) []string {
	t.Helper()
	parsed, err := tpl.Parse(doc, artifactDocs())
	require.NoError(t, err)
	vars := map[string][]byte{}
	for name, value := range variables {
		vars[name] = mustHex(t, value)
	}
	info, err := d.Arkd.Info(t.Context())
	require.NoError(t, err)
	inst, err := parsed.Instantiate(tpl.Context{
		Keys: tpl.Keys{
			Operator: d.Operator, Emulator: d.Emulator, BatchCosigner: d.BatchCosigner,
			ExitDelay: info.UnilateralExitDelay,
		},
		Variables: vars,
	})
	require.NoError(t, err)
	addresses := make([]string, len(parsed.Inputs()))
	for i, slot := range parsed.Inputs() {
		if !slot.Onchain {
			addresses[i] = arkAddress(t, d, inst.PkScript(i))
			continue
		}
		addr, err := address.NewAddressTaproot(
			inst.PkScript(i)[2:], &chaincfg.RegressionNetParams,
		)
		require.NoError(t, err)
		addresses[i] = addr.EncodeAddress()
	}
	return addresses
}
