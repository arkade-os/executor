package execution

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/arkade-os/arkd/pkg/ark-lib/asset"
	"github.com/arkade-os/arkd/pkg/ark-lib/extension"
	"github.com/arkade-os/arkd/pkg/ark-lib/intent"
	"github.com/arkade-os/arkd/pkg/ark-lib/script"
	"github.com/arkade-os/arkd/pkg/ark-lib/tree"
	"github.com/arkade-os/arkd/pkg/ark-lib/txutils"
	"github.com/arkade-os/emulator/pkg/arkade"
	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/pkg/template"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// Intent is a template transaction turned into what arkd registers: its proof and message, and
// what the batch must pay for it.
type Intent struct {
	Tx              *psbt.Packet // the logical transaction, its inputs holding their leaves
	Proof           string
	Message         string
	Outputs         []*wire.TxOut // the offchain outputs
	Onchain         []*wire.TxOut
	boarding        []bool
	swept           []bool
	hasArkadePacket bool
}

// BuildIntent builds the transaction of inst spending coins, one per input in order, and the intent
// registering it under the batch cosigner key; txs hold the transactions that created the coins.
func BuildIntent(
	inst *template.Instance, inputs []delegation.Input, coins []delegation.Coin,
	txs map[string]*wire.MsgTx, fee template.Fee, batchCosigner *btcec.PublicKey, swept []bool,
) (*Intent, error) {
	act, sources, err := buildChecked(inst, inputs, coins, txs, fee, swept)
	if err != nil {
		return nil, err
	}
	tx := act.Tx.UnsignedTx
	offchain := len(tx.TxOut) - len(act.Onchain)
	if act.Extension >= 0 {
		offchain = act.Extension
	}
	in := &Intent{
		Tx: act.Tx, Outputs: tx.TxOut[:offchain], boarding: boardingOf(coins), swept: swept,
	}
	for _, i := range act.Onchain {
		in.Onchain = append(in.Onchain, tx.TxOut[i])
	}
	ext, err := extension.NewExtensionFromTx(tx)
	if err != nil && !errors.Is(err, extension.ErrExtensionNotFound) {
		return nil, err
	}
	in.hasArkadePacket = hasArkadePacket(ext)
	if in.hasArkadePacket {
		emu, err := arkade.FindEmulatorPacket(tx)
		if err != nil {
			return nil, err
		}
		ext = withEmulatorPacket(ext, emu)
	}
	in.Message, err = intent.RegisterMessage{
		BaseMessage:          intent.BaseMessage{Type: intent.IntentMessageTypeRegister},
		OnchainOutputIndexes: append([]int{}, act.Onchain...),
		CosignersPublicKeys:  []string{hex.EncodeToString(batchCosigner.SerializeCompressed())},
	}.Encode()
	if err != nil {
		return nil, err
	}
	proof, err := in.proof(sources, ext, act.Extension)
	if err != nil {
		return nil, err
	}
	if in.Proof, err = proof.B64Encode(); err != nil {
		return nil, err
	}
	return in, nil
}

func (in *Intent) Forfeits(
	connectors map[string]*psbt.Packet, forfeitScript []byte,
) ([]string, error) {
	tx := in.Tx.UnsignedTx
	var forfeits []string
	for i, txin := range tx.TxIn {
		if !in.forfeited(i) {
			continue
		}
		assigned := connectors[txin.PreviousOutPoint.String()]
		if assigned == nil || assigned.UnsignedTx == nil {
			return nil, fmt.Errorf("connector is missing for vtxo %s", txin.PreviousOutPoint)
		}
		connector := assigned.UnsignedTx
		vout := slices.IndexFunc(connector.TxOut, func(out *wire.TxOut) bool {
			return !bytes.Equal(out.PkScript, txutils.ANCHOR_PKSCRIPT)
		})
		if vout < 0 {
			return nil, fmt.Errorf("connector not found for vtxo %s", txin.PreviousOutPoint)
		}
		seq, locktime, err := forfeitLocks(in.Tx.Inputs[i].TaprootLeafScript[0].Script)
		if err != nil {
			return nil, err
		}
		forfeit, err := tree.BuildForfeitTx(
			[]*wire.OutPoint{
				&txin.PreviousOutPoint,
				{Hash: connector.TxHash(), Index: uint32(vout)},
			},
			[]uint32{seq, wire.MaxTxInSequenceNum},
			[]*wire.TxOut{in.Tx.Inputs[i].WitnessUtxo, connector.TxOut[vout]},
			forfeitScript,
			locktime,
		)
		if err != nil {
			return nil, err
		}
		forfeit.Inputs[0].TaprootLeafScript = in.Tx.Inputs[i].TaprootLeafScript
		if err := copyConditionWitness(forfeit, 0, in.Tx, i); err != nil {
			return nil, err
		}
		raw, err := forfeit.B64Encode()
		if err != nil {
			return nil, err
		}
		forfeits = append(forfeits, raw)
	}
	return forfeits, nil
}

// arkd signs a boarding input of the commitment transaction only when it carries its leaf and
// prevout.
func (in *Intent) BoardingCommitment(commitment string) (string, error) {
	if !slices.Contains(in.boarding, true) {
		return "", nil
	}
	tx, err := psbt.NewFromRawBytes(strings.NewReader(commitment), true)
	if err != nil {
		return "", fmt.Errorf("commitment tx: %w", err)
	}
	for i := range tx.Inputs {
		tx.Inputs[i].TaprootLeafScript = nil
	}
	for i, txin := range in.Tx.UnsignedTx.TxIn {
		if !in.isBoarding(i) {
			continue
		}
		j := slices.IndexFunc(
			tx.UnsignedTx.TxIn,
			func(c *wire.TxIn) bool { return c.PreviousOutPoint == txin.PreviousOutPoint },
		)
		if j < 0 {
			return "", fmt.Errorf("commitment tx omits boarding input %s", txin.PreviousOutPoint)
		}
		tx.Inputs[j].TaprootLeafScript = in.Tx.Inputs[i].TaprootLeafScript
		tx.Inputs[j].WitnessUtxo = in.Tx.Inputs[i].WitnessUtxo
		if err := copyConditionWitness(tx, j, in.Tx, i); err != nil {
			return "", err
		}
	}
	return tx.B64Encode()
}

func (in *Intent) isBoarding(i int) bool { return i < len(in.boarding) && in.boarding[i] }
func (in *Intent) isSwept(i int) bool    { return i < len(in.swept) && in.swept[i] }
func (in *Intent) forfeited(i int) bool  { return !in.isBoarding(i) && !in.isSwept(i) }

func (in *Intent) proof(
	sources []*template.Source, ext extension.Extension, extIndex int,
) (*intent.Proof, error) {
	tx := in.Tx.UnsignedTx
	proof, err := intent.New(in.Message, in.proofInputs(), slices.Clone(tx.TxOut))
	if err != nil {
		return nil, fmt.Errorf("build intent proof: %w", err)
	}
	proof.UnsignedTx.LockTime = tx.LockTime
	for i := range proof.Inputs {
		src := in.Tx.Inputs[max(i-1, 0)] // the message shares input 1's script
		proof.Inputs[i].TaprootLeafScript = src.TaprootLeafScript
		proof.Inputs[i].Unknowns = append(proof.Inputs[i].Unknowns, src.Unknowns...)
		if i == 0 || !in.hasArkadePacket {
			continue
		}
		// the emulator reads the transaction funding each input
		if err := txutils.SetArkPsbtField(
			&proof.Packet, i, arkade.PrevArkTxField, *sources[i-1].Tx,
		); err != nil {
			return nil, err
		}
	}
	if extIndex >= 0 {
		shifted, err := shiftInputs(ext, 1)
		if err != nil {
			return nil, err
		}
		out, err := shifted.TxOut()
		if err != nil {
			return nil, err
		}
		proof.UnsignedTx.TxOut[extIndex] = out
	}
	return proof, nil
}

func (in *Intent) proofInputs() []intent.Input {
	inputs := make([]intent.Input, len(in.Tx.UnsignedTx.TxIn))
	for i, txin := range in.Tx.UnsignedTx.TxIn {
		inputs[i] = intent.Input{
			OutPoint: &txin.PreviousOutPoint, Sequence: txin.Sequence,
			WitnessUtxo: in.Tx.Inputs[i].WitnessUtxo,
		}
	}
	return inputs
}

// arkd rebuilds the vtxo's nSequence and the forfeit's nLockTime from a CLTV multisig leaf.
func forfeitLocks(leaf []byte) (sequence, locktime uint32, err error) {
	closure, err := script.DecodeClosure(leaf)
	if err != nil {
		return 0, 0, fmt.Errorf("forfeit leaf: %w", err)
	}
	if cltv, ok := closure.(*script.CLTVMultisigClosure); ok {
		return wire.MaxTxInSequenceNum - 1, uint32(cltv.Locktime), nil
	}
	return wire.MaxTxInSequenceNum, 0, nil
}

func boardingOf(coins []delegation.Coin) []bool {
	out := make([]bool, len(coins))
	for i, c := range coins {
		out[i] = c.Onchain
	}
	return out
}

// the extension package parses the emulator packet as opaque bytes
func withEmulatorPacket(ext extension.Extension, emu arkade.EmulatorPacket) extension.Extension {
	out := make(extension.Extension, 0, len(ext))
	for _, p := range ext {
		if p.Type() != arkade.PacketType {
			out = append(out, p)
		}
	}
	return append(out, emu)
}

func shiftInputs(ext extension.Extension, by uint16) (extension.Extension, error) {
	out := make(extension.Extension, 0, len(ext))
	for _, p := range ext {
		switch p := p.(type) {
		case arkade.EmulatorPacket:
			entries := make([]arkade.EmulatorEntry, len(p))
			for i, e := range p {
				e.Vin += by
				entries[i] = e
			}
			shifted, err := arkade.NewPacket(entries...)
			if err != nil {
				return nil, err
			}
			out = append(out, shifted)
		case asset.Packet:
			groups := make([]asset.AssetGroup, 0, len(p))
			for _, g := range p {
				ins := slices.Clone(g.Inputs)
				for i := range ins {
					if ins[i].Type == asset.AssetInputTypeLocal {
						ins[i].Vin += by
					}
				}
				shifted, err := asset.NewAssetGroup(
					g.AssetId, g.ControlAsset, ins, g.Outputs, g.Metadata,
				)
				if err != nil {
					return nil, err
				}
				groups = append(groups, *shifted)
			}
			shifted, err := asset.NewPacket(groups)
			if err != nil {
				return nil, err
			}
			out = append(out, shifted)
		default:
			out = append(out, p)
		}
	}
	return out, nil
}

func hasArkadePacket(ext extension.Extension) bool {
	return ext.GetPacketByType(arkade.PacketType) != nil
}
