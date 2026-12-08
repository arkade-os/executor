//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/arkade-os/executor/test/daemon"
	"github.com/stretchr/testify/require"
)

func TestOnchainDelegationIsSignedAndBroadcast(t *testing.T) {
	d := start(t)
	doc, err := os.ReadFile("../../internal/core/domain/execution/testdata/onchain_arkade.json")
	require.NoError(t, err)
	w := registerDelegation(t, d, registerDocument(t, d, daemon.EmulatedByArkd(doc)), nil)
	faucet(t, w.Inputs[0].Address, 20_000)

	require.Eventually(t, func() bool {
		attempts := attemptsOf(t, d, w.Id)
		return len(attempts) == 1 && attempts[0].Status == "succeeded"
	}, 2*time.Minute, time.Second, "the payout was never broadcast")
}

func mine(t *testing.T, n int) {
	t.Helper()
	out, err := exec.Command("nigiri", "rpc", "-generate", strconv.Itoa(n)).CombinedOutput()
	require.NoError(t, err, string(out))
}
