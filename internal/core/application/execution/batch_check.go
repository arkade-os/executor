package execution

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/arkade-os/arkd/pkg/ark-lib/extension"
	"github.com/arkade-os/arkd/pkg/ark-lib/script"
	"github.com/arkade-os/arkd/pkg/ark-lib/tree"
	"github.com/arkade-os/arkd/pkg/ark-lib/txutils"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

const blockInterval = 10 * time.Minute

type delivery struct {
	out    *wire.TxOut
	assets map[string]uint64
}

func (r *current) checkTree(
	commitment *psbt.Packet, vtxoTree *tree.TxTree, forfeit, cosigner *btcec.PublicKey,
) error {
	if vtxoTree == nil {
		return errors.New("batch has no vtxo tree")
	}
	if err := tree.ValidateVtxoTree(vtxoTree, commitment, forfeit, r.expiry); err != nil {
		return fmt.Errorf("vtxo tree: %w", err)
	}
	var wanted []delivery
	for _, h := range r.intents {
		outputs, err := deliveriesOf(h.intent.Tx.UnsignedTx)
		if err != nil {
			return fmt.Errorf("intent %s: %w", h.proofTxid(), err)
		}
		wanted = append(wanted, outputs[:len(h.intent.Outputs)]...)
	}
	delivered, err := cosignedLeaves(vtxoTree, schnorr.SerializePubKey(cosigner))
	if err != nil {
		return fmt.Errorf("vtxo tree: %w", err)
	}
	if !delivers(delivered, wanted) {
		return errors.New("vtxo tree does not deliver the outputs under the batch cosigner key")
	}
	return r.checkOnchain(commitment)
}

func (r *current) checkOnchain(commitment *psbt.Packet) error {
	var onchain []delivery
	for _, h := range r.intents {
		for _, out := range h.intent.Onchain {
			onchain = append(onchain, delivery{out: out})
		}
	}
	paid := make([]delivery, len(commitment.UnsignedTx.TxOut))
	for i, out := range commitment.UnsignedTx.TxOut {
		paid[i] = delivery{out: out}
	}
	if !delivers(paid, onchain) {
		return errors.New("commitment tx does not pay the registered onchain outputs")
	}
	return nil
}

func (r *current) onchainOnly() bool {
	inTree := func(h *registration) bool { return len(h.intent.Outputs) > 0 }
	return !slices.ContainsFunc(r.intents, inTree)
}

func (r *current) checkFinalization(ev ports.BatchFinalization) error {
	commitment, err := psbt.NewFromRawBytes(strings.NewReader(ev.CommitmentTx), true)
	if err != nil || commitment.UnsignedTx == nil {
		return errors.New("finalization has no commitment tx")
	}
	txid := commitment.UnsignedTx.TxHash()
	if r.commitment == "" {
		if err := r.checkOnchain(commitment); err != nil {
			return err
		}
	} else if txid.String() != r.commitment {
		return errors.New("finalization commitment tx differs from the one signed")
	}
	if ev.ConnectorTree != nil {
		root := ev.ConnectorTree.Root
		if root == nil || len(root.UnsignedTx.TxIn) == 0 ||
			root.UnsignedTx.TxIn[0].PreviousOutPoint.Hash != txid {
			return errors.New("connector tree is not rooted in the commitment tx")
		}
	}
	return nil
}

func lifetimeOf(expiry arklib.RelativeLocktime) time.Duration {
	if expiry.Type == arklib.LocktimeTypeBlock {
		return time.Duration(expiry.Value) * blockInterval
	}
	return time.Duration(expiry.Value) * time.Second
}

func delivers(delivered, wanted []delivery) bool {
	left := slices.Clone(delivered)
	wanted = slices.Clone(wanted)
	slices.SortStableFunc(wanted, func(a, b delivery) int { return len(b.assets) - len(a.assets) })
	for _, w := range wanted {
		i := slices.IndexFunc(left, func(d delivery) bool {
			if d.out.Value != w.out.Value || !bytes.Equal(d.out.PkScript, w.out.PkScript) {
				return false
			}
			for id, amount := range w.assets {
				if d.assets[id] != amount {
					return false
				}
			}
			return true
		})
		if i < 0 {
			return false
		}
		left = slices.Delete(left, i, i+1)
	}
	return true
}

func deliveriesOf(tx *wire.MsgTx) ([]delivery, error) {
	out := make([]delivery, len(tx.TxOut))
	for i, txOut := range tx.TxOut {
		out[i] = delivery{out: txOut}
	}
	ext, err := extension.NewExtensionFromTx(tx)
	if errors.Is(err, extension.ErrExtensionNotFound) {
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("extension of %s: %w", tx.TxHash(), err)
	}
	for _, group := range ext.GetAssetPacket() {
		if group.IsIssuance() {
			continue
		}
		for _, o := range group.Outputs {
			if int(o.Vout) >= len(out) {
				continue
			}
			if out[o.Vout].assets == nil {
				out[o.Vout].assets = map[string]uint64{}
			}
			out[o.Vout].assets[group.AssetId.String()] += o.Amount
		}
	}
	return out, nil
}

func cosignedLeaves(node *tree.TxTree, key []byte) ([]delivery, error) {
	cosigners, err := txutils.ParseCosignerKeysFromArkPsbt(node.Root, 0)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(cosigners, func(k *btcec.PublicKey) bool {
		return bytes.Equal(schnorr.SerializePubKey(k), key)
	}) {
		return nil, nil
	}
	if len(node.Children) == 0 {
		return deliveriesOf(node.Root.UnsignedTx)
	}
	var out []delivery
	for _, child := range node.Children {
		leaves, err := cosignedLeaves(child, key)
		if err != nil {
			return nil, err
		}
		out = append(out, leaves...)
	}
	return out, nil
}

func sweepTapTreeRoot(forfeitKey *btcec.PublicKey, expiry arklib.RelativeLocktime) ([]byte, error) {
	sweep, err := (&script.CSVMultisigClosure{
		MultisigClosure: script.MultisigClosure{PubKeys: []*btcec.PublicKey{forfeitKey}},
		Locktime:        expiry,
	}).Script()
	if err != nil {
		return nil, err
	}
	root := txscript.AssembleTaprootScriptTree(txscript.NewBaseTapLeaf(sweep)).RootNode.TapHash()
	return root.CloneBytes(), nil
}
