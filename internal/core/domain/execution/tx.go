// Package execution turns a delegation's coins into the transactions arkd takes, and schedules
// them.
package execution

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"github.com/arkade-os/arkd/pkg/ark-lib/asset"
	"github.com/arkade-os/arkd/pkg/ark-lib/extension"
	"github.com/arkade-os/arkd/pkg/ark-lib/offchain"
	"github.com/arkade-os/arkd/pkg/ark-lib/txutils"
	"github.com/arkade-os/emulator/pkg/arkade"
	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/pkg/template"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
)

// ErrBadTx marks a template transaction that does not spend what it was given.
var ErrBadTx = errors.New("bad template transaction")

var (
	errEmptyTemplateTx       = errors.New("template tx is empty")
	errLeafNotInTree         = errors.New("selected leaf is not in the registered tree")
	errNotTaproot            = errors.New("input is not taproot")
	errInvalidTemplateOutput = errors.New("invalid template output")
)

func BuildOffchain(
	inst *template.Instance, inputs []delegation.Input, coins []delegation.Coin,
	txs map[string]*wire.MsgTx, fee template.Fee, unroll []byte,
) ([]delegation.Tx, error) {
	act, sources, err := buildChecked(inst, inputs, coins, txs, fee, nil)
	if err != nil {
		return nil, err
	}
	ins := make([]offchain.VtxoInput, len(coins))
	for i, c := range coins {
		leaf := act.Tx.Inputs[i].TaprootLeafScript[0]
		ctrl, err := txscript.ParseControlBlock(leaf.ControlBlock)
		if err != nil {
			return nil, err
		}
		ins[i] = offchain.VtxoInput{
			Outpoint: &sources[i].Outpoint,
			Amount:   int64(c.Amount),
			Tapscript: &waddrmgr.Tapscript{
				ControlBlock: ctrl, RevealedScript: leaf.Script,
			},
			RevealedTapscripts: inputs[c.Input].Tapscripts,
		}
	}
	ark, checkpoints, err := offchain.BuildTxs(ins, act.Tx.UnsignedTx.TxOut, unroll)
	if err != nil {
		return nil, err
	}
	for i := range coins {
		if err := copyConditionWitness(ark, i, act.Tx, i); err != nil {
			return nil, err
		}
		if err := copyConditionWitness(checkpoints[i], 0, act.Tx, i); err != nil {
			return nil, err
		}
		if err := copyArkadeTweaks(ark, act.Tx, i); err != nil {
			return nil, err
		}
	}
	out := make([]delegation.Tx, 0, 1+len(checkpoints))
	for i, p := range append([]*psbt.Packet{ark}, checkpoints...) {
		var raw bytes.Buffer
		if err := p.Serialize(&raw); err != nil {
			return nil, err
		}
		out = append(
			out,
			delegation.Tx{Raw: raw.Bytes(), Txid: p.UnsignedTx.TxHash().String(), Spends: i == 0},
		)
	}
	return out, nil
}

// BuildOnchain builds the bitcoin transaction of inst spending coins, one per input in order, for the
// emulator to sign; txs hold the transactions that created the coins.
func BuildOnchain(
	inst *template.Instance, inputs []delegation.Input, coins []delegation.Coin,
	txs map[string]*wire.MsgTx, fee template.Fee,
) (*psbt.Packet, error) {
	act, sources, err := buildChecked(inst, inputs, coins, txs, fee, nil)
	if err != nil {
		return nil, err
	}
	for i, src := range sources {
		if err := txutils.SetArkPsbtField(act.Tx, i, arkade.PrevoutTxField, *src.Tx); err != nil {
			return nil, err
		}
	}
	return act.Tx, nil
}

// arkd runs the leaf with an input's condition witness wherever it checks that input's signatures.
func copyConditionWitness(dst *psbt.Packet, j int, src *psbt.Packet, i int) error {
	witness, err := txutils.GetArkPsbtConditionWitness(src, i)
	if err != nil || witness == nil {
		return err
	}
	return txutils.SetArkPsbtField(dst, j, txutils.ConditionWitnessField, witness)
}

func buildChecked(
	inst *template.Instance, inputs []delegation.Input, coins []delegation.Coin,
	txs map[string]*wire.MsgTx, fee template.Fee, swept []bool,
) (*template.Action, []*template.Source, error) {
	sources, err := sourcesOf(coins, txs)
	if err != nil {
		return nil, nil, err
	}
	for i := range sources {
		sources[i].Swept = i < len(swept) && swept[i]
	}
	act, err := inst.Build(sources, fee)
	if err != nil {
		return nil, nil, fmt.Errorf("build: %w", err)
	}
	if err := checkTx(act.Tx, coins, inputs); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrBadTx, err)
	}
	return act, sources, nil
}

// sourcesOf pairs each coin with the transaction that created it, which must pay it exactly.
func sourcesOf(coins []delegation.Coin, txs map[string]*wire.MsgTx) ([]*template.Source, error) {
	sources := make([]*template.Source, len(coins))
	for i, c := range coins {
		op, err := wire.NewOutPointFromString(c.Outpoint)
		if err != nil {
			return nil, err
		}
		script, err := hex.DecodeString(c.Script)
		if err != nil {
			return nil, err
		}
		tx := txs[op.Hash.String()]
		if tx == nil || int(op.Index) >= len(tx.TxOut) {
			return nil, fmt.Errorf("coin %s: missing source output", c.Outpoint)
		}
		if prev := tx.TxOut[op.Index]; prev.Value != int64(c.Amount) ||
			!bytes.Equal(prev.PkScript, script) {
			return nil, fmt.Errorf("coin %s differs from its source output", c.Outpoint)
		}
		held, err := heldAt(tx, op.Index)
		if err != nil {
			return nil, fmt.Errorf("coin %s: %w", c.Outpoint, err)
		}
		sources[i] = &template.Source{
			Outpoint: *op, Tx: tx, Amount: c.Amount, Assets: held, Expiry: c.ExpiresAt,
			CreatedAt: c.CreatedAt,
		}
	}
	return sources, nil
}

// heldAt lists the assets the asset packet of tx puts on its output at index.
func heldAt(tx *wire.MsgTx, index uint32) ([]template.Asset, error) {
	ext, err := extension.NewExtensionFromTx(tx)
	if errors.Is(err, extension.ErrExtensionNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var held []template.Asset
	for i, g := range ext.GetAssetPacket() {
		id := g.AssetId
		if id == nil {
			if id, err = asset.NewAssetId(tx.TxHash().String(), uint16(i)); err != nil {
				return nil, err
			}
		}
		raw, err := id.Serialize()
		if err != nil {
			return nil, err
		}
		for _, o := range g.Outputs {
			if uint32(o.Vout) == index {
				held = append(held, template.Asset{ID: raw, Amount: o.Amount})
			}
		}
	}
	return held, nil
}

// checkTx checks that the template transaction spends exactly the coins, at the inputs' scripts,
// through leaves of their trees.
func checkTx(tx *psbt.Packet, coins []delegation.Coin, inputs []delegation.Input) error {
	if tx == nil || tx.UnsignedTx == nil {
		return errEmptyTemplateTx
	}
	if len(tx.Inputs) != len(coins) || len(tx.UnsignedTx.TxIn) != len(coins) {
		return fmt.Errorf("template tx has %d inputs for %d coins", len(tx.Inputs), len(coins))
	}
	for i, c := range coins {
		in := tx.Inputs[i]
		if in.WitnessUtxo == nil || len(in.TaprootLeafScript) != 1 {
			return fmt.Errorf("template tx input %d lacks its witness utxo or tap leaf", i)
		}
		if tx.UnsignedTx.TxIn[i].PreviousOutPoint.String() != c.Outpoint {
			return fmt.Errorf("template tx input %d spends another coin", i)
		}
		script, err := hex.DecodeString(c.Script)
		if err != nil {
			return err
		}
		if in.WitnessUtxo.Value != int64(c.Amount) ||
			!bytes.Equal(in.WitnessUtxo.PkScript, script) {
			return fmt.Errorf("template tx input %d witness utxo does not match", i)
		}
		if c.Input >= len(inputs) || inputs[c.Input].Script != c.Script {
			return fmt.Errorf("coin %d is not at the script of its input", i)
		}
		leaf := in.TaprootLeafScript[0]
		if !slices.Contains(inputs[c.Input].Tapscripts, hex.EncodeToString(leaf.Script)) {
			return errLeafNotInTree
		}
		control, err := txscript.ParseControlBlock(leaf.ControlBlock)
		if err != nil {
			return err
		}
		if !txscript.IsPayToTaproot(script) {
			return errNotTaproot
		}
		if err := txscript.VerifyTaprootLeafCommitment(
			control, script[2:], leaf.Script,
		); err != nil {
			return err
		}
	}
	var inAmt, outAmt int64
	for _, c := range coins {
		inAmt += int64(c.Amount)
	}
	for _, out := range tx.UnsignedTx.TxOut {
		if out == nil || out.Value < 0 {
			return errInvalidTemplateOutput
		}
		outAmt += out.Value
	}
	if outAmt > inAmt {
		return fmt.Errorf("template tx outputs %d exceed its inputs %d", outAmt, inAmt)
	}
	return nil
}

func copyArkadeTweaks(dst, src *psbt.Packet, i int) error {
	fields, err := txutils.GetArkPsbtFields(src, i, txutils.ArkadeTweakField)
	if err != nil || len(fields) == 0 {
		return err
	}
	return txutils.SetArkPsbtField(dst, i, txutils.ArkadeTweakField, fields[0])
}
