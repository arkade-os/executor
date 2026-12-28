package execution

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"math"

	delegationapp "github.com/arkade-os/executor/internal/core/application/delegation"
	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/internal/core/domain/execution"
	"github.com/arkade-os/executor/pkg/template"
	"github.com/btcsuite/btcd/psbt/v2"
	log "github.com/sirupsen/logrus"
)

func (s *Service) spendOnchain(
	ctx context.Context, inst *delegationapp.Instance, a delegation.Attempt,
	coins []delegation.Coin,
) {
	fail := func(err error) { s.send(attemptFailed{attempt: a, err: err, retryIn: s.limits.RetryDelay}) }
	ptx, err := s.buildOnchain(ctx, inst, coins)
	if err != nil {
		fail(err)
		return
	}
	var raw bytes.Buffer
	if err := ptx.Serialize(&raw); err != nil {
		fail(err)
		return
	}
	txid := ptx.UnsignedTx.TxHash().String()
	tx := delegation.Tx{Raw: raw.Bytes(), Txid: txid, Onchain: true, Spends: true}
	s.submit(ctx, &a, []delegation.Tx{tx}, func() error {
		encoded := base64.StdEncoding.EncodeToString(raw.Bytes())
		if err := s.emulator.SubmitOnchainTx(ctx, encoded); err != nil {
			return fmt.Errorf("emulator: %w", refusal(ctx, err))
		}
		log.WithFields(log.Fields{"delegation": a.DelegationID, "txid": txid}).
			Info("onchain tx broadcast by arkd")
		return nil
	})
}

func (s *Service) buildOnchain(
	ctx context.Context, inst *delegationapp.Instance, coins []delegation.Coin,
) (*psbt.Packet, error) {
	txs, err := s.sources(ctx, coins)
	if err != nil {
		return nil, err
	}
	rate, err := s.chain.FeeRate(ctx)
	if err != nil {
		return nil, fmt.Errorf("fee rate: %w", err)
	}
	info, err := s.ark.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("arkd info: %w", err)
	}
	fee := template.Fee{
		Dust:    info.Dust,
		Onchain: func(vsize int) uint64 { return uint64(math.Ceil(rate * float64(vsize))) },
	}
	return execution.BuildOnchain(inst.Template, inst.Delegation.Inputs, coins, txs, fee)
}
