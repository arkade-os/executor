package arkd

import (
	"context"
	"strings"
	"testing"

	"github.com/arkade-os/arkd/pkg/ark-lib/extension"
	"github.com/arkade-os/arkd/pkg/ark-lib/script"
	"github.com/arkade-os/arkd/pkg/ark-lib/txsigner"
	"github.com/arkade-os/arkd/pkg/ark-lib/txutils"
	"github.com/arkade-os/emulator/pkg/arkade"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func TestSubmitTx(t *testing.T) {
	signer, other := testKey(1), testKey(2)
	covenant := []byte{arkade.OP_1}
	tweaked := arkade.ComputeArkadeScriptPrivateKey(signer, arkade.ArkadeScriptHash(covenant))
	leaf, err := (&script.MultisigClosure{
		PubKeys: []*btcec.PublicKey{signer.PubKey(), tweaked.PubKey()},
	}).Script()
	require.NoError(t, err)
	checkpoint := spend(t, wire.OutPoint{Index: 7}, leaf, nil)
	arkTx := spend(t, wire.OutPoint{Hash: checkpoint.UnsignedTx.TxHash()}, leaf, covenant)
	foreign := spend(t, wire.OutPoint{Index: 8}, leaf, nil)
	signedTx := sign(t, arkTx, signer, tweaked)
	signedCheckpoint := sign(t, checkpoint, signer, tweaked)
	signedForeign := sign(t, foreign, signer, tweaked)
	forged, moved := decode(t, encode(t, checkpoint)), decode(t, signedForeign)
	forged.Inputs[0].TaprootScriptSpendSig = moved.Inputs[0].TaprootScriptSpendSig

	fixtures := []struct {
		name, signedTx, signedCheckpoint, refused string
	}{
		{
			name: "both of arkd's keys sign both transactions", signedTx: signedTx,
			signedCheckpoint: signedCheckpoint,
		},
		{
			name: "the checkpoint misses the tweaked key", signedTx: signedTx,
			signedCheckpoint: sign(t, checkpoint, signer), refused: "missing signature",
		},
		{
			name: "the ark tx is unsigned", signedTx: encode(t, arkTx),
			signedCheckpoint: signedCheckpoint, refused: "no tapscript signatures",
		},
		{
			name: "another key signs", signedTx: signedTx,
			signedCheckpoint: sign(t, checkpoint, other), refused: "missing signature",
		},
		{
			name: "another checkpoint is signed", signedTx: signedTx,
			signedCheckpoint: signedForeign, refused: "is not among the signed ones",
		},
		{
			name: "a signature over another transaction", signedTx: signedTx,
			signedCheckpoint: encode(t, forged), refused: "invalid sig",
		},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			ark := &cosigner{signedTx: f.signedTx, signedCheckpoints: []string{f.signedCheckpoint}}
			_, _, err := NewEmulator(ark).SubmitTx(
				t.Context(), encode(t, arkTx), []string{encode(t, checkpoint)},
			)
			if f.refused == "" {
				require.NoError(t, err)
				require.True(t, ark.finalized)
				return
			}
			require.ErrorContains(t, err, f.refused)
			require.False(t, ark.finalized, "nothing is finalized on signatures not verified")
		})
	}
}

func TestSubmitOnchainTx(t *testing.T) {
	funding := wire.NewMsgTx(2)
	funding.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: 1}})
	funding.AddTxOut(wire.NewTxOut(10_000, []byte{0x51}))
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Hash: funding.TxHash()}})
	tx.AddTxOut(wire.NewTxOut(9_000, []byte{0x51}))
	ptx, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)
	taptree := txutils.TapTree{"51"}
	require.NoError(t, txutils.SetArkPsbtField(ptx, 0, txutils.VtxoTaprootTreeField, taptree))
	require.NoError(t, txutils.SetArkPsbtField(ptx, 0, arkade.PrevoutTxField, *funding))
	encoded, err := ptx.B64Encode()
	require.NoError(t, err)

	ark := &cosigner{}
	signed, broadcast, err := NewEmulator(ark).SubmitOnchainTx(t.Context(), encoded)
	require.NoError(t, err)
	require.Empty(t, signed)
	require.True(t, broadcast, "arkd broadcasts what it cosigns")

	cosigned := decode(t, ark.tx)
	require.Equal(t, tx.TxHash(), cosigned.UnsignedTx.TxHash())
	prevoutTxs, err := txutils.GetArkPsbtFields(cosigned, 0, arkade.PrevoutTxField)
	require.NoError(t, err)
	require.Empty(t, prevoutTxs, "arkd attaches the funding transaction itself")
	taptrees, err := txutils.GetArkPsbtFields(cosigned, 0, txutils.VtxoTaprootTreeField)
	require.NoError(t, err)
	require.Equal(t, []txutils.TapTree{taptree}, taptrees)
}

type cosigner struct {
	ports.Signer
	tx                string
	signedTx          string
	signedCheckpoints []string
	finalized         bool
}

func (c *cosigner) CosignOnchainTx(_ context.Context, tx string) (string, error) {
	c.tx = tx
	return "", nil
}

func (c *cosigner) SubmitTx(
	context.Context, string, []string,
) (string, string, []string, error) {
	return "txid", c.signedTx, c.signedCheckpoints, nil
}

func (c *cosigner) FinalizeTx(context.Context, string, []string) error {
	c.finalized = true
	return nil
}

func spend(t *testing.T, prevout wire.OutPoint, leaf, covenant []byte) *psbt.Packet {
	t.Helper()
	tx := wire.NewMsgTx(3)
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: prevout})
	tx.AddTxOut(wire.NewTxOut(10_000, []byte{0x51}))
	if covenant != nil {
		packet, err := arkade.NewPacket(arkade.EmulatorEntry{Vin: 0, Script: covenant})
		require.NoError(t, err)
		out, err := extension.Extension{packet}.TxOut()
		require.NoError(t, err)
		tx.AddTxOut(out)
	}
	ptx, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)
	closure, err := script.DecodeClosure(leaf)
	require.NoError(t, err)
	vtxoScript := script.TapscriptsVtxoScript{Closures: []script.Closure{closure}}
	tapKey, taptree, err := vtxoScript.TapTree()
	require.NoError(t, err)
	pkScript, err := script.P2TRScript(tapKey)
	require.NoError(t, err)
	proof, err := taptree.GetTaprootMerkleProof(txscript.NewBaseTapLeaf(leaf).TapHash())
	require.NoError(t, err)
	ptx.Inputs[0].WitnessUtxo = wire.NewTxOut(10_000, pkScript)
	ptx.Inputs[0].TaprootLeafScript = []*psbt.TaprootTapLeafScript{{
		ControlBlock: proof.ControlBlock, Script: leaf, LeafVersion: txscript.BaseLeafVersion,
	}}
	return ptx
}

func sign(t *testing.T, tx *psbt.Packet, keys ...*btcec.PrivateKey) string {
	t.Helper()
	ptx := decode(t, encode(t, tx))
	fetcher, err := txutils.GetPrevOutputFetcher(ptx)
	require.NoError(t, err)
	hashes := txscript.NewTxSigHashes(ptx.UnsignedTx, fetcher)
	for _, key := range keys {
		require.NoError(t, txsigner.SignTapscriptInput(ptx, 0, key, hashes))
	}
	return encode(t, ptx)
}

func encode(t *testing.T, tx *psbt.Packet) string {
	t.Helper()
	encoded, err := tx.B64Encode()
	require.NoError(t, err)
	return encoded
}

func decode(t *testing.T, raw string) *psbt.Packet {
	t.Helper()
	ptx, err := psbt.NewFromRawBytes(strings.NewReader(raw), true)
	require.NoError(t, err)
	return ptx
}

func testKey(scalar uint32) *btcec.PrivateKey {
	var s btcec.ModNScalar
	s.SetInt(scalar)
	return btcec.PrivKeyFromScalar(&s)
}
