package daemon

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestOnchainCoinIsCosignedAndBroadcastByArkd(t *testing.T) {
	d := Start(t)
	templateID, w := onchainDelegation(t, d)

	outpoint := d.Chain.Fund(w.Inputs[0].Script, 10_000)
	d.Chain.Mine(1)
	attempts := waitAttempts(t, d, w.ID, 1, "succeeded")
	require.Equal(t, "onchain", attempts[0].Kind)
	require.Equal(t, []string{outpoint}, attempts[0].Coins)
	require.Empty(t, attempts[0].Error)
	require.Equal(t, []string{attempts[0].Txid}, d.Arkd.cosigned())

	txs := d.Chain.Broadcasts()
	require.Len(t, txs, 1, "arkd broadcasts, the daemon does not broadcast again")
	require.Equal(t, txs[0].TxHash().String(), attempts[0].Txid)
	require.Equal(t, outpoint, txs[0].TxIn[0].PreviousOutPoint.String())
	require.Equal(t, "spent", coinsOf(t, d, w.ID)[0].Status)
	require.Zero(t, failures(t, d, templateID))
}

func TestArkdRefusingAnOnchainTxChargesTheTemplate(t *testing.T) {
	d := Start(t, WithRetryDelay(time.Hour))
	d.Arkd.Refuse(status.Error(codes.InvalidArgument, "covenant not satisfied"))
	templateID, w := onchainDelegation(t, d)

	d.Chain.Fund(w.Inputs[0].Script, 10_000)
	d.Chain.Mine(1)
	attempts := waitAttempts(t, d, w.ID, 1, "failed")
	require.Contains(t, attempts[0].Error, "covenant not satisfied")
	require.Empty(t, d.Chain.Broadcasts())
	require.Eventually(
		t, func() bool { return failures(t, d, templateID) == 1 }, 5*time.Second,
		50*time.Millisecond,
	)
}

func TestArkdFailingToBroadcastAnOnchainTxIsNotCharged(t *testing.T) {
	d := Start(t, WithRetryDelay(time.Hour))
	d.Chain.RefuseBroadcast(errors.New("electrum: min relay fee not met (code 1)"))
	templateID, w := onchainDelegation(t, d)

	d.Chain.Fund(w.Inputs[0].Script, 10_000)
	d.Chain.Mine(1)
	attempts := waitAttempts(t, d, w.ID, 1, "failed")
	require.Contains(t, attempts[0].Error, "please retry")
	require.Equal(t, "present", coinsOf(t, d, w.ID)[0].Status)
	time.Sleep(200 * time.Millisecond)
	require.Zero(t, failures(t, d, templateID))
}

func onchainDelegation(t *testing.T, d *Daemon) (string, delegation) {
	t.Helper()
	doc, err := os.ReadFile("../../internal/core/domain/execution/testdata/onchain_arkade.json")
	require.NoError(t, err)
	templateID := registerDoc(t, d, EmulatedByArkd(doc))
	w := registerDelegationWith(t, d, templateID, nil)
	require.True(t, w.Inputs[0].Onchain)
	return templateID, w
}
