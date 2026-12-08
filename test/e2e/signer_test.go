//go:build e2e

package e2e

import (
	"encoding/hex"
	"testing"
	"time"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/arkade-os/arkd/pkg/client-lib/client"
	executorv1 "github.com/arkade-os/executor/api-spec/protobuf/gen/executor/v1"
	template "github.com/arkade-os/executor/pkg/template"
	"github.com/arkade-os/executor/pkg/template/artifact"
	"github.com/arkade-os/executor/templates"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestArkdRenewsTheContractsOfTheRetiredEmulator(t *testing.T) {
	d := start(t)
	for _, doc := range templates.EmulatorArtifacts {
		_, err := d.registry.RegisterArtifact(
			t.Context(), &executorv1.RegisterArtifactRequest{Document: string(doc)},
		)
		require.NoError(t, err)
	}
	templateID := registerDocument(t, d, templates.EmulatorTemplates["renew.json"])
	o := newOwner(t, d)
	keys := o.keys
	keys.Emulator = retiredEmulator(t)
	address := retiredRenewalAddress(t, keys, o.variables(0))

	_, err := d.client.RegisterDelegation(t.Context(), &executorv1.RegisterDelegationRequest{
		TemplateId: templateID, Variables: o.variables(0),
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err), "no new contract on the retired key")

	resp, err := d.client.RegisterDelegation(t.Context(), &executorv1.RegisterDelegationRequest{
		TemplateId: templateID, Variables: o.variables(0), Addresses: []string{address},
	})
	require.NoError(t, err)
	w := resp.Delegation
	require.Equal(t, address, w.Inputs[0].Address)
	pay(t, fundedWallet(t), address)
	require.Equal(t, delegateAmount, landed(t, d, w, w, 1)[0].Amount)
}

func retiredEmulator(t *testing.T) *btcec.PublicKey {
	t.Helper()
	ark, err := client.NewClient(arkURL, "e2e")
	require.NoError(t, err)
	t.Cleanup(ark.Close)
	info, err := ark.GetInfo(t.Context())
	require.NoError(t, err)
	for _, signer := range info.DeprecatedSignerPubKeys {
		if signer.CutoffDate == 0 || time.Now().Before(time.Unix(signer.CutoffDate, 0)) {
			return parseKey(t, signer.PubKey)
		}
	}
	require.Fail(t, "arkd's signer holds no deprecated key: see ARKD_SIGNER_DEPRECATED_KEYS")
	return nil
}

func retiredRenewalAddress(
	t *testing.T, keys template.Keys, variables map[string]string,
) string {
	t.Helper()
	docs := map[string][]byte{}
	for _, doc := range templates.EmulatorArtifacts {
		a, err := artifact.Parse(doc)
		require.NoError(t, err)
		docs[a.ID()] = doc
	}
	tpl, err := template.Parse(templates.EmulatorTemplates["renew.json"], docs)
	require.NoError(t, err)
	vars := map[string][]byte{}
	for name, value := range variables {
		vars[name], err = hex.DecodeString(value)
		require.NoError(t, err)
	}
	inst, err := tpl.Instantiate(template.Context{Keys: keys, Variables: vars})
	require.NoError(t, err)
	key, err := schnorr.ParsePubKey(inst.PkScript(0)[2:])
	require.NoError(t, err)
	address, err := (&arklib.Address{
		HRP: arklib.BitcoinRegTest.Addr, Signer: keys.Operator, VtxoTapKey: key,
	}).EncodeV0()
	require.NoError(t, err)
	return address
}
