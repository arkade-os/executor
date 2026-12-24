package daemon

import (
	"bytes"
	"context"
	"slices"
	"strings"

	"github.com/arkade-os/arkd/pkg/ark-lib/txsigner"
	"github.com/arkade-os/emulator/pkg/arkade"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (a *ark) HangBeforeSubmit(on bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.hangSubmit = on
}

func (a *ark) HangAfterFinalize(on bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.hangFinalize = on
}

func (a *ark) SubmitTx(
	ctx context.Context, arkTx string, checkpoints []string,
) (string, string, []string, error) {
	a.mu.Lock()
	hang := a.hangSubmit
	a.mu.Unlock()
	if hang {
		<-ctx.Done()
		return "", "", nil, ctx.Err()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refuse != nil {
		return "", "", nil, a.refuse
	}
	tweaked := a.tweakedKeys(arkTx)
	txid, signedArk, err := a.signAsServer(arkTx, tweaked...)
	if err != nil {
		return "", "", nil, status.Error(codes.InvalidArgument, err.Error())
	}
	signed := make([]string, len(checkpoints))
	for i, cp := range checkpoints {
		if _, signed[i], err = a.signAsServer(cp, tweaked...); err != nil {
			return "", "", nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}
	a.sinceRestart.submitted = append(a.sinceRestart.submitted, txid)
	return txid, signedArk, signed, nil
}

func (a *ark) FinalizeTx(ctx context.Context, txid string, _ []string) error {
	a.mu.Lock()
	a.sinceRestart.finalized = append(a.sinceRestart.finalized, txid)
	hang := a.hangFinalize
	a.mu.Unlock()
	if hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (a *ark) SubmitOnchainTx(ctx context.Context, raw string) (string, error) {
	a.mu.Lock()
	refuse := a.refuse
	_, signed, err := a.signAsServer(raw, a.tweakedKeys(raw)...)
	a.mu.Unlock()
	if refuse != nil {
		return "", refuse
	}
	if err != nil {
		return "", status.Error(codes.InvalidArgument, err.Error())
	}
	ptx, err := psbt.NewFromRawBytes(strings.NewReader(signed), true)
	if err != nil {
		return "", status.Error(codes.InvalidArgument, err.Error())
	}
	for i, in := range ptx.Inputs {
		if len(in.TaprootScriptSpendSig) == 0 {
			return "", status.Errorf(codes.InvalidArgument, "input %d names no signer key", i)
		}
	}
	txid, err := a.chain.Broadcast(ctx, ptx.UnsignedTx)
	if err != nil {
		return "", status.Error(codes.Internal, "something went wrong, please retry")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sinceRestart.cosigned = append(a.sinceRestart.cosigned, txid)
	return txid, nil
}

func (a *ark) signAsServer(raw string, tweaked ...*btcec.PrivateKey) (string, string, error) {
	ptx, err := psbt.NewFromRawBytes(strings.NewReader(raw), true)
	if err != nil {
		return "", "", err
	}
	prevouts := map[wire.OutPoint]*wire.TxOut{}
	for i, in := range ptx.Inputs {
		prevouts[ptx.UnsignedTx.TxIn[i].PreviousOutPoint] = in.WitnessUtxo
	}
	hashes := txscript.NewTxSigHashes(ptx.UnsignedTx, txscript.NewMultiPrevOutFetcher(prevouts))
	for i, in := range ptx.Inputs {
		if len(in.TaprootLeafScript) != 1 {
			continue
		}
		for _, key := range append(a.signerKeys(), tweaked...) {
			if !bytes.Contains(
				in.TaprootLeafScript[0].Script, schnorr.SerializePubKey(key.PubKey()),
			) {
				continue
			}
			if err := txsigner.SignTapscriptInput(ptx, i, key, hashes); err != nil {
				return "", "", err
			}
		}
	}
	signed, err := ptx.B64Encode()
	return ptx.UnsignedTx.TxHash().String(), signed, err
}

func (a *ark) tweakedKeys(raw string) []*btcec.PrivateKey {
	ptx, err := psbt.NewFromRawBytes(strings.NewReader(raw), true)
	if err != nil {
		return nil
	}
	packet, _ := arkade.FindEmulatorPacket(ptx.UnsignedTx)
	var keys []*btcec.PrivateKey
	for _, entry := range packet {
		for _, signer := range a.signerKeys() {
			keys = append(keys, arkade.ComputeArkadeScriptPrivateKey(
				signer, arkade.ArkadeScriptHash(entry.Script),
			))
		}
	}
	return keys
}

func (a *ark) submitted() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.sinceRestart.submitted)
}

func (a *ark) finalized() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.sinceRestart.finalized)
}

func (a *ark) cosigned() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.sinceRestart.cosigned)
}
