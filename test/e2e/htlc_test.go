//go:build e2e

package e2e

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	clientlib "github.com/arkade-os/arkd/pkg/client-lib"
	executorv1 "github.com/arkade-os/executor/api-spec/protobuf/gen/executor/v1"
	"github.com/arkade-os/executor/test/daemon"
	"github.com/btcsuite/btcd/address/v2"
	"github.com/stretchr/testify/require"
)

func TestHTLCSettlesAVirtualOutput(t *testing.T) {
	if !arkdEmulates {
		t.Skip("needs an arkd whose signer emulates")
	}
	for _, f := range []struct {
		template string
		refund   bool
	}{
		{template: "claim.json"},
		{template: "refund.json", refund: true},
		{template: "claim_batch.json"},
		{template: "refund_batch.json", refund: true},
	} {
		t.Run(f.template, func(t *testing.T) {
			d := start(t)
			w, swap := htlcDelegation(t, d, f.template)
			funding, err := fundedWallet(t).SendOffChain(
				t.Context(), []clientlib.Receiver{{To: w.Inputs[0].Address, Amount: 10_000}},
			)
			require.NoError(t, err)
			paidTo := hex.EncodeToString(swap.receiverScript)
			if f.refund {
				paidTo = "5120" + swap.variables["sender_program"]
			}
			paid := waitForVtxo(t, d, paidTo, funding)
			require.LessOrEqual(t, paid.Amount, uint64(10_000))
			require.Greater(t, paid.Amount, uint64(9_000))
			oneSucceeded(t, d, w.Id)
		})
	}
}

func TestHTLCSwapsAnAsset(t *testing.T) {
	if !arkdEmulates {
		t.Skip("needs an arkd whose signer emulates")
	}
	for _, f := range []struct {
		template string
		refund   bool
	}{
		{template: "claim.json"},
		{template: "refund.json", refund: true},
		{template: "claim_batch.json"},
		{template: "refund_batch.json", refund: true},
	} {
		t.Run(f.template, func(t *testing.T) {
			d := start(t)
			alice := fundedWallet(t)
			var asset clientlib.Asset
			require.Eventually(t, func() bool {
				issued, err := alice.IssueAsset(t.Context(), assetAmount, nil, nil)
				if err == nil {
					asset = clientlib.Asset{AssetId: issued.IssuedAssets[0].String(), Amount: assetAmount}
				}
				return err == nil
			}, time.Minute, 2*time.Second)
			w, swap := htlcDelegation(t, d, f.template)
			funding := strings.TrimSuffix(pay(t, alice, w.Inputs[0].Address, asset), ":0")
			paidTo := hex.EncodeToString(swap.receiverScript)
			if f.refund {
				paidTo = "5120" + swap.variables["sender_program"]
			}
			paid := waitForVtxo(t, d, paidTo, funding)
			require.Equal(t, []clientlib.Asset{asset}, paid.Assets)
			oneSucceeded(t, d, w.Id)
		})
	}
}

func TestHTLCSettlesAnL1Output(t *testing.T) {
	if !arkdEmulates {
		t.Skip("needs an arkd whose signer emulates")
	}
	for _, template := range []string{"claim_onchain.json", "refund_onchain.json"} {
		t.Run(template, func(t *testing.T) {
			d := start(t)
			w, _ := htlcDelegation(t, d, template)
			faucet(t, w.Inputs[0].Address, 20_000)
			require.Eventually(t, func() bool {
				return len(succeededOf(t, d, w.Id)) == 1
			}, 3*time.Minute, time.Second, "the HTLC was never settled")
		})
	}
}

func htlcDelegation(t *testing.T, d executor, file string) (*executorv1.Delegation, swap) {
	t.Helper()
	dir := filepath.Join("..", "..", "templates", "htlc")
	raw, err := os.ReadFile(filepath.Join(dir, "artifacts", "vhtlc.json"))
	require.NoError(t, err)
	_, err = d.registry.RegisterArtifact(
		t.Context(), &executorv1.RegisterArtifactRequest{Document: string(raw)},
	)
	require.NoError(t, err)
	doc, err := os.ReadFile(filepath.Join(dir, file))
	require.NoError(t, err)
	id := registerDocument(t, d, doc)

	s := newSwap(t, d, id)
	// arkd compares a timestamp with the median time past, which an idle regtest leaves far behind
	// the clock
	s.variables["refund_locktime"] = daemon.ScriptNum(medianTime(t))
	s.variables["max_fee"] = daemon.ScriptNum(1000)
	s.variables["preimage_hash"] = hex.EncodeToString(address.Hash160(s.preimage))
	var declared struct{ Variables map[string]string }
	require.NoError(t, json.Unmarshal(doc, &declared))
	variables := map[string]string{}
	for name := range declared.Variables {
		variables[name] = s.variables[name]
	}
	return registerDelegation(t, d, id, variables), s
}
