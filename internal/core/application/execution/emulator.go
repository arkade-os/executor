package execution

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/arkade-os/arkd/pkg/ark-lib/txutils"
	"github.com/arkade-os/emulator/pkg/arkade"
	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/internal/core/domain/execution"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// forEmulator encodes the attempt's offchain txs, the ark tx first, for the emulator: the ark tx
// carries the transaction funding each input, which the emulator reads to check the checkpoints.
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

// arkd signs a boarding input of the commitment transaction only when it carries its leaf and
// prevout.
func boardingCommitment(in *execution.Intent, commitment string) (string, error) {
	if in.Vtxos() == len(in.Tx.UnsignedTx.TxIn) {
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
		if i >= len(in.Boarding) || !in.Boarding[i] {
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
		if err := execution.CopyConditionWitness(tx, j, in.Tx, i); err != nil {
			return "", err
		}
	}
	return tx.B64Encode()
}
