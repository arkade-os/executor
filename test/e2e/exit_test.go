//go:build e2e

package e2e

import (
	"crypto/rand"
	"encoding/hex"
	"testing"
	"time"

	"github.com/arkade-os/executor/test/daemon"
	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/stretchr/testify/require"
)

func TestDefaultCollabExit(t *testing.T) {
	d := start(t)
	alice := fundedWallet(t)
	for _, def := range defaultTemplates(t, "collab_exit.json") {
		t.Run(def.compiler, func(t *testing.T) {
			hash := make([]byte, 20)
			_, err := rand.Read(hash)
			require.NoError(t, err)
			wpkh, err := address.NewAddressWitnessPubKeyHash(hash, &chaincfg.RegressionNetParams)
			require.NoError(t, err)
			tr, err := address.NewAddressTaproot(
				schnorr.SerializePubKey(pubKey(t)), &chaincfg.RegressionNetParams,
			)
			require.NoError(t, err)

			for _, tc := range []struct {
				name    string
				payee   address.Address
				version int64
			}{
				{name: "segwit v0", payee: wpkh, version: 0},
				{name: "taproot", payee: tr, version: 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					script, err := txscript.PayToAddrScript(tc.payee)
					require.NoError(t, err)
					const maxFee = 1_000
					variables := newOwner(t, d).variables(maxFee)
					delete(variables, "renewal_window")
					variables["dest_version"] = daemon.ScriptNum(tc.version)
					variables["dest_program"] = hex.EncodeToString(tc.payee.ScriptAddress())
					variables["dest_script"] = hex.EncodeToString(script)
					w := registerDelegation(t, d, def.templateID, variables)
					pay(t, alice, w.Inputs[0].Address)
					oneSucceeded(t, d, w.Id)
					mine(t, 1)

					var paid []struct {
						Value int64 `json:"value"`
					}
					require.Eventually(t, func() bool {
						getJSON(t, explorerURL+"/address/"+tc.payee.EncodeAddress()+"/utxo", &paid)
						return len(paid) == 1
					}, 30*time.Second, time.Second, "the payee was not paid")
					require.GreaterOrEqual(t, paid[0].Value, int64(delegateAmount)-maxFee)
				})
			}
		})
	}
}
