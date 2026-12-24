package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/arkade-os/arkd/pkg/ark-lib/txutils"
	"github.com/arkade-os/emulator/pkg/arkade"
	delegationapp "github.com/arkade-os/executor/internal/core/application/delegation"
	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/internal/core/domain/execution"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/arkade-os/executor/pkg/template"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	log "github.com/sirupsen/logrus"
)

func (s *Service) spend(coins []delegation.Coin) {
	select {
	case s.slots <- struct{}{}:
	case <-s.ctx.Done():
		return
	}
	defer func() { <-s.slots }()
	outpoints := outpointsOf(coins)
	ctx, cancel := context.WithTimeout(s.ctx, s.limits.AttemptTimeout)
	defer cancel()
	inst, err := s.delegations.Instance(ctx, coins[0].DelegationID)
	if err != nil {
		log.WithError(err).
			WithField("delegation", coins[0].DelegationID).
			Error("instantiate template")
		s.send(skipped{coins: outpoints})
		return
	}
	switch {
	case inst.Disabled, early(inst.Template, coins, time.Now()):
		s.send(skipped{coins: outpoints})
		return
	case inst.Type == template.Proof:
		s.send(intentReady{coins: coins, urgent: urgent(inst.Template, coins)})
		return
	}
	a, err := inst.Delegation.Attempt(coins)
	if err != nil {
		log.WithError(err).WithField("delegation", coins[0].DelegationID).Warn("no attempt")
		s.send(skipped{coins: outpoints})
		return
	}
	if inst.Type == template.Onchain {
		s.spendOnchain(ctx, inst, a, coins)
		return
	}
	txs, sources, err := s.buildOffchain(ctx, inst, coins)
	if err != nil {
		s.send(attemptFailed{attempt: a, err: err, retryIn: s.limits.RetryDelay})
		return
	}
	s.submit(ctx, &a, txs, func() error {
		// the emulator signing last submits and finalizes at arkd
		if err := s.cosign(ctx, txs, sources); err != nil {
			return err
		}
		log.WithFields(log.Fields{
			"delegation": a.DelegationID, "txid": strings.Join(a.Spenders(), ","),
		}).Info("offchain tx finalized by the emulator")
		return nil
	})
}

func (s *Service) submit(
	ctx context.Context, a *delegation.Attempt, txs []delegation.Tx, cosign func() error,
) {
	fail := func(err error) {
		s.send(attemptFailed{attempt: *a, err: err, retryIn: s.limits.RetryDelay})
	}
	if err := a.Submit(txs...); err != nil {
		fail(err)
		return
	}
	if err := s.attempts.AddOrUpdate(ctx, a); err != nil {
		log.WithError(err).WithField("delegation", a.DelegationID).Error("record attempt")
		s.send(skipped{coins: a.Coins})
		return
	}
	s.send(attemptUpdate{attempt: *a})
	if err := cosign(); err != nil {
		fail(err)
		return
	}
	s.send(attemptDone{attempt: *a})
}

func (s *Service) buildOffchain(
	ctx context.Context, inst *delegationapp.Instance, coins []delegation.Coin,
) ([]delegation.Tx, []*wire.MsgTx, error) {
	txs, err := s.sources(ctx, coins)
	if err != nil {
		return nil, nil, err
	}
	var built []delegation.Tx
	if err := priced(ctx, s.ark, func(info ports.ArkInfo) (err error) {
		fee := template.Fee{Intent: info.IntentFees, Dust: info.Dust}
		built, err = execution.BuildOffchain(
			inst.Template, inst.Delegation.Inputs, coins, txs, fee, info.CheckpointTapscript,
		)
		return err
	}); err != nil {
		return nil, nil, err
	}
	sources := make([]*wire.MsgTx, len(coins))
	for i, c := range coins {
		txid, _, _ := strings.Cut(c.Outpoint, ":")
		sources[i] = txs[txid]
	}
	return built, sources, nil
}

func (s *Service) sources(
	ctx context.Context, coins []delegation.Coin,
) (map[string]*wire.MsgTx, error) {
	txs := map[string]*wire.MsgTx{}
	var virtual []string
	for _, c := range coins {
		txid, _, _ := strings.Cut(c.Outpoint, ":")
		if _, ok := txs[txid]; ok || slices.Contains(virtual, txid) {
			continue
		}
		if !c.Onchain {
			virtual = append(virtual, txid)
			continue
		}
		tx, err := s.chain.Transaction(ctx, txid)
		if err != nil {
			return nil, fmt.Errorf("transaction %s: %w", txid, err)
		}
		txs[txid] = tx
	}
	if len(virtual) > 0 {
		found, err := s.indexer.VirtualTxs(ctx, virtual)
		if err != nil {
			return nil, err
		}
		maps.Copy(txs, found)
	}
	return txs, nil
}

// cosign has the emulator sign the transaction last: it submits and finalizes it at arkd.
func (s *Service) cosign(ctx context.Context, txs []delegation.Tx, sources []*wire.MsgTx) error {
	ark, checkpoints, err := forEmulator(txs, sources)
	if err != nil {
		return err
	}
	if err := s.emulator.SubmitTx(ctx, ark, checkpoints); err != nil {
		return fmt.Errorf("emulator: %w", refusal(ctx, err))
	}
	return nil
}

func forEmulator(txs []delegation.Tx, sources []*wire.MsgTx) (string, []string, error) {
	if len(txs) == 0 {
		return "", nil, errors.New("no offchain tx")
	}
	packets := make([]*psbt.Packet, len(txs))
	for i, tx := range txs {
		p, err := psbt.NewFromRawBytes(bytes.NewReader(tx.Raw), false)
		if err != nil {
			return "", nil, fmt.Errorf("tx %s: %w", tx.Txid, err)
		}
		packets[i] = p
	}
	for i, src := range sources {
		if err := txutils.SetArkPsbtField(packets[0], i, arkade.PrevArkTxField, *src); err != nil {
			return "", nil, err
		}
	}
	encoded := make([]string, len(packets))
	for i, p := range packets {
		var err error
		if encoded[i], err = p.B64Encode(); err != nil {
			return "", nil, err
		}
	}
	return encoded[0], encoded[1:], nil
}

func early(inst *template.Instance, coins []delegation.Coin, now time.Time) bool {
	return slices.ContainsFunc(coins, func(c delegation.Coin) bool {
		return c.Onchain && dueAt(inst, c, now).After(now)
	})
}

// arkd tells of a fee change only in its answer to a call, and an unaffordable build makes none.
func priced(ctx context.Context, ark ports.Signer, build func(ports.ArkInfo) error) error {
	info, err := ark.Info(ctx)
	if err != nil {
		return fmt.Errorf("arkd info: %w", err)
	}
	err = build(info)
	if !errors.Is(err, template.ErrUnaffordable) {
		return err
	}
	fresh, freshErr := ark.FreshInfo(ctx)
	if freshErr != nil {
		return err
	}
	return build(fresh)
}

func urgent(inst *template.Instance, coins []delegation.Coin) bool {
	expiring := func(c delegation.Coin) bool { return inst.ExpiryLead(c.Input) > 0 }
	return !slices.ContainsFunc(coins, expiring)
}
