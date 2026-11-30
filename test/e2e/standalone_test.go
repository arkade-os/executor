//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	executorv1 "github.com/arkade-os/executor/api-spec/protobuf/gen/executor/v1"
	"github.com/arkade-os/executor/internal/config"
	"github.com/stretchr/testify/require"
)

const emulatorURL = "localhost:7073"

func TestStandaloneEmulatorSignsAnIntent(t *testing.T) {
	d := start(t, withStandaloneEmulator)
	w := registerDelegation(
		t, d, registerStandaloneTemplate(t, d, "renew.json"), newOwner(t, d).variables(0),
	)
	pay(t, fundedWallet(t), w.Inputs[0].Address)
	require.Equal(t, delegateAmount, landed(t, d, w, w, 1)[0].Amount)
}

func TestStandaloneEmulatorSignsAnOffchainTx(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "pkg", "template", "testdata", "vhtlc_claim.json"))
	require.NoError(t, err)
	paid, _ := swapClaim(t, start(t, withStandaloneEmulator), doc)
	require.EqualValues(t, 10_000, paid.Amount)
}

func TestStandaloneEmulatorSignsAnOnchainTx(t *testing.T) {
	d := start(t, withStandaloneEmulator)
	doc, err := os.ReadFile("../../internal/core/domain/execution/testdata/onchain_arkade.json")
	require.NoError(t, err)
	w := registerDelegation(t, d, registerDocument(t, d, doc), nil)
	faucet(t, w.Inputs[0].Address, 20_000)

	require.Eventually(t, func() bool {
		attempts := attemptsOf(t, d, w.Id)
		return len(attempts) == 1 && attempts[0].Status == "succeeded"
	}, 2*time.Minute, time.Second, "the payout was never broadcast")
}

func withStandaloneEmulator(c *config.Config) { c.EmulatorURL = emulatorURL }

func registerStandaloneTemplate(t *testing.T, d executor, file string) string {
	t.Helper()
	dir := filepath.Join("..", "..", "templates", "emulator")
	paths, err := filepath.Glob(filepath.Join(dir, "artifacts", "*.json"))
	require.NoError(t, err)
	for _, p := range paths {
		doc, err := os.ReadFile(p)
		require.NoError(t, err)
		_, err = d.registry.RegisterArtifact(
			t.Context(), &executorv1.RegisterArtifactRequest{Document: string(doc)},
		)
		require.NoError(t, err)
	}
	doc, err := os.ReadFile(filepath.Join(dir, file))
	require.NoError(t, err)
	return registerDocument(t, d, doc)
}
