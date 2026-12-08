package execution

import (
	"bytes"
	"strings"
	"testing"

	"github.com/arkade-os/arkd/pkg/ark-lib/txutils"
	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/internal/core/domain/execution"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func TestForEmulator(t *testing.T) {
	source := wire.NewMsgTx(3)
	source.AddTxOut(wire.NewTxOut(1000, []byte{0x51}))
	ark := leafTx(t, testKey(1).PubKey(), wire.OutPoint{Hash: source.TxHash()})
	checkpoint := leafTx(t, testKey(1).PubKey(), wire.OutPoint{Hash: [32]byte{2}})
	txs := []delegation.Tx{rawTx(t, ark), rawTx(t, checkpoint)}

	got, checkpoints, err := forEmulator(txs, []*wire.MsgTx{source})
	require.NoError(t, err)
	require.Len(t, checkpoints, 1)

	plain, err := ark.B64Encode()
	require.NoError(t, err)
	require.NotEqual(t, plain, got, "the ark tx carries the source")
	plainCheckpoint, err := checkpoint.B64Encode()
	require.NoError(t, err)
	require.Equal(t, plainCheckpoint, checkpoints[0])

	_, _, err = forEmulator(nil, nil)
	require.Error(t, err)
	_, _, err = forEmulator([]delegation.Tx{{Raw: []byte("nope")}}, nil)
	require.Error(t, err)
}

func TestBoardingCommitment(t *testing.T) {
	operator := testKey(1)
	boarding := leafTx(t, operator.PubKey(), wire.OutPoint{Hash: [32]byte{1}})
	preimage := wire.TxWitness{{1}}
	require.NoError(
		t, txutils.SetArkPsbtField(boarding, 0, txutils.ConditionWitnessField, preimage),
	)
	in := &execution.Intent{Tx: boarding, Boarding: []bool{true}}
	vtxo := leafTx(t, operator.PubKey(), wire.OutPoint{Hash: [32]byte{2}})
	other := leafTx(t, operator.PubKey(), wire.OutPoint{Hash: [32]byte{9}})

	t.Run("carries the leaf, prevout and condition of the boarding input", func(t *testing.T) {
		got, err := boardingCommitment(in, commitmentOf(t, boarding))
		require.NoError(t, err)
		tx, err := psbt.NewFromRawBytes(strings.NewReader(got), true)
		require.NoError(t, err)
		require.Empty(t, tx.Inputs[0].TaprootLeafScript, "arkd's input is not the intent's")
		require.Equal(t, boarding.Inputs[0].TaprootLeafScript, tx.Inputs[1].TaprootLeafScript)
		require.Equal(t, boarding.Inputs[0].WitnessUtxo, tx.Inputs[1].WitnessUtxo)
		witness, err := txutils.GetArkPsbtConditionWitness(tx, 1)
		require.NoError(t, err)
		require.Equal(t, preimage, witness)
	})

	t.Run("is empty for an intent without a boarding input", func(t *testing.T) {
		got, err := boardingCommitment(
			&execution.Intent{Tx: vtxo, Boarding: []bool{false}}, commitmentOf(t, vtxo),
		)
		require.NoError(t, err)
		require.Empty(t, got)
	})

	fixtures := []struct {
		name       string
		commitment string
		want       string
	}{
		{name: "not a psbt", commitment: "nope", want: "commitment tx"},
		{
			name:       "a commitment without the boarding input",
			commitment: mustEncode(t, other), want: "omits boarding input",
		},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			_, err := boardingCommitment(in, f.commitment)
			require.ErrorContains(t, err, f.want)
		})
	}
}

// leafTx spends prev, a one-leaf taproot output whose leaf is <key> OP_CHECKSIG.
func leafTx(t *testing.T, key *btcec.PublicKey, prev wire.OutPoint) *psbt.Packet {
	t.Helper()
	leaf, err := txscript.NewScriptBuilder().
		AddData(schnorr.SerializePubKey(key)).
		AddOp(txscript.OP_CHECKSIG).
		Script()
	require.NoError(t, err)
	tree := txscript.AssembleTaprootScriptTree(txscript.NewBaseTapLeaf(leaf))
	internal := testKey(9).PubKey()
	root := tree.RootNode.TapHash()
	outputKey := txscript.ComputeTaprootOutputKey(internal, root[:])
	pkScript, err := txscript.PayToTaprootScript(outputKey)
	require.NoError(t, err)
	control := tree.LeafMerkleProofs[0].ToControlBlock(internal)
	controlBytes, err := control.ToBytes()
	require.NoError(t, err)

	tx, err := psbt.New(
		[]*wire.OutPoint{&prev}, []*wire.TxOut{wire.NewTxOut(900, pkScript)}, 2, 0,
		[]uint32{wire.MaxTxInSequenceNum},
	)
	require.NoError(t, err)
	tx.Inputs[0].WitnessUtxo = wire.NewTxOut(1000, pkScript)
	tx.Inputs[0].TaprootLeafScript = []*psbt.TaprootTapLeafScript{
		{ControlBlock: controlBytes, Script: leaf, LeafVersion: txscript.BaseLeafVersion},
	}
	return tx
}

// commitmentOf is a commitment transaction of arkd's input and the first input of spender.
func commitmentOf(t *testing.T, spender *psbt.Packet) string {
	t.Helper()
	tx := wire.NewMsgTx(3)
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: 7}})
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: spender.UnsignedTx.TxIn[0].PreviousOutPoint})
	tx.AddTxOut(wire.NewTxOut(30_000, []byte{0x51}))
	commitment, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)
	commitment.Inputs[0].WitnessUtxo = wire.NewTxOut(10_000, []byte{0x51})
	commitment.Inputs[0].TaprootLeafScript = spender.Inputs[0].TaprootLeafScript
	return mustEncode(t, commitment)
}

func rawTx(t *testing.T, p *psbt.Packet) delegation.Tx {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, p.Serialize(&buf))
	return delegation.Tx{Raw: buf.Bytes(), Txid: p.UnsignedTx.TxHash().String()}
}

func mustEncode(t *testing.T, p *psbt.Packet) string {
	t.Helper()
	out, err := p.B64Encode()
	require.NoError(t, err)
	return out
}

func testKey(scalar uint32) *btcec.PrivateKey {
	var s btcec.ModNScalar
	s.SetInt(scalar)
	return btcec.PrivKeyFromScalar(&s)
}
