package execution

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/pkg/template"
	"github.com/arkade-os/executor/templates"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func TestUrgent(t *testing.T) {
	owner, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	coins := []delegation.Coin{{Outpoint: strings.Repeat("ab", 32) + ":0", Amount: 1000}}
	for _, tc := range []struct {
		name     string
		inst     *template.Instance
		expected bool
	}{
		{
			name: "renewal",
			inst: instance(t, templates.EmulatorTemplates["renew.json"], map[string]string{
				"owner":          hex.EncodeToString(owner.PubKey().SerializeCompressed()),
				"exit_delay":     scriptNum(1<<22 | 1),
				"renewal_window": scriptNum(1024),
				"max_fee":        scriptNum(1000),
			}),
		},
		{
			name: "no expiry schedule", inst: instance(t, fixture(t, "minimal.json"), nil),
			expected: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, urgent(tc.inst, coins))
		})
	}
}

func TestForEmulator(t *testing.T) {
	t.Run("the ark tx carries the source", func(t *testing.T) {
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
	})

	t.Run("no offchain tx", func(t *testing.T) {
		_, _, err := forEmulator(nil, nil)
		require.Error(t, err)
	})

	t.Run("a tx that is not a psbt", func(t *testing.T) {
		_, _, err := forEmulator([]delegation.Tx{{Raw: []byte("nope")}}, nil)
		require.Error(t, err)
	})
}

func leafTx(t *testing.T, key *btcec.PublicKey, prev wire.OutPoint) *psbt.Packet {
	t.Helper()
	leaf, err := txscript.NewScriptBuilder().
		AddData(schnorr.SerializePubKey(key)).AddOp(txscript.OP_CHECKSIG).Script()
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

func rawTx(t *testing.T, p *psbt.Packet) delegation.Tx {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, p.Serialize(&buf))
	return delegation.Tx{Raw: buf.Bytes(), Txid: p.UnsignedTx.TxHash().String()}
}

func testKey(scalar uint32) *btcec.PrivateKey {
	var s btcec.ModNScalar
	s.SetInt(scalar)
	return btcec.PrivKeyFromScalar(&s)
}
