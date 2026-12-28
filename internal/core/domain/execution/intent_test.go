package execution

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/arkade-os/arkd/pkg/ark-lib/arkfee"
	"github.com/arkade-os/arkd/pkg/ark-lib/asset"
	"github.com/arkade-os/arkd/pkg/ark-lib/extension"
	"github.com/arkade-os/arkd/pkg/ark-lib/intent"
	"github.com/arkade-os/arkd/pkg/ark-lib/script"
	"github.com/arkade-os/arkd/pkg/ark-lib/tree"
	"github.com/arkade-os/arkd/pkg/ark-lib/txutils"
	"github.com/arkade-os/emulator/pkg/arkade"
	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/pkg/template"
	"github.com/arkade-os/executor/pkg/template/artifact"
	"github.com/arkade-os/executor/templates"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

var now = time.Unix(1_800_000_000, 0)

func TestBuildIntentRenewsTheCoinInFullWithProofAndMessage(t *testing.T) {
	r := newRenewal(t, 1000)
	in, err := r.intent(template.Fee{Dust: 330})
	require.NoError(t, err)
	require.True(t, in.hasArkadePacket)
	require.Len(t, in.Outputs, 1)
	require.Equal(t, int64(10_000), in.Outputs[0].Value, "the coin renews in full")
	require.Equal(t, r.coin.Script, hex.EncodeToString(in.Outputs[0].PkScript), "at its own script")
	require.Empty(t, in.Onchain)

	var msg intent.RegisterMessage
	require.NoError(t, msg.Decode(in.Message))
	require.Equal(t, []int{}, msg.OnchainOutputIndexes)
	require.Equal(
		t, []string{hex.EncodeToString(r.batchCosigner.PubKey().SerializeCompressed())},
		msg.CosignersPublicKeys,
	)
	require.Contains(t, in.Message, `"onchain_output_indexes":[]`)

	proof, err := psbt.NewFromRawBytes(strings.NewReader(in.Proof), true)
	require.NoError(t, err)
	require.Len(t, proof.Inputs, 2, "the message, then the coin")
	require.Equal(t, r.coin.Outpoint, proof.UnsignedTx.TxIn[1].PreviousOutPoint.String())
	require.Equal(t, in.Tx.Inputs[0].TaprootLeafScript, proof.Inputs[1].TaprootLeafScript)
	require.Equal(
		t, in.Tx.Inputs[0].TaprootLeafScript, proof.Inputs[0].TaprootLeafScript,
		"the message shares input 1's script",
	)

	own, err := arkade.FindEmulatorPacket(in.Tx.UnsignedTx)
	require.NoError(t, err)
	shifted, err := arkade.FindEmulatorPacket(proof.UnsignedTx)
	require.NoError(t, err)
	require.Equal(t, own[0].Vin+1, shifted[0].Vin, "every input reference moves for the message")
	require.Equal(t, own[0].Script, shifted[0].Script)
}

func TestBuildIntentDeductsTheIntentFeeAndRefusesAboveMaxFee(t *testing.T) {
	r := newRenewal(t, 1000)
	fee := template.Fee{Dust: 330, Intent: arkfee.Config{IntentOffchainInputProgram: "500.0"}}
	in, err := r.intent(fee)
	require.NoError(t, err)
	require.Equal(t, int64(9_500), in.Outputs[0].Value)

	capped := newRenewal(t, 100)
	_, err = capped.intent(fee)
	require.ErrorIs(t, err, template.ErrIneligible)
	require.ErrorContains(t, err, "exceeds the cap 100")
	free := newRenewal(t, 0)
	_, err = free.intent(fee)
	require.ErrorContains(t, err, "exceeds the cap 0")
	_, err = free.intent(template.Fee{Dust: 330})
	require.NoError(t, err, "no fee, no cap to exceed")
}

func TestBuildIntentPricesSweptCoinsAsRecoverable(t *testing.T) {
	r := newRenewal(t, 1000)
	fee := template.Fee{
		Dust: 330,
		Intent: arkfee.Config{
			IntentOffchainInputProgram: "inputType == 'recoverable' ? 0.0 : 500.0",
		},
	}
	in, err := r.intent(fee, true)
	require.NoError(t, err)
	require.Equal(t, int64(10_000), in.Outputs[0].Value, "a swept coin pays no fee")
	require.Equal(t, []bool{true}, in.swept)

	in, err = r.intent(fee)
	require.NoError(t, err)
	require.Equal(t, int64(9_500), in.Outputs[0].Value)
}

func TestBuildIntentRefusesCoinNotMatchingItsFundingTxOrTree(t *testing.T) {
	r := newRenewal(t, 1000)
	_, err := BuildIntent(
		r.inst, r.inputs, []delegation.Coin{r.coin}, nil, template.Fee{Dust: 330},
		r.batchCosigner.PubKey(), nil,
	)
	require.ErrorContains(t, err, "missing source output")
	moved := r.coin
	moved.Script = "5120" + strings.Repeat("00", 32)
	_, err = BuildIntent(
		r.inst, r.inputs, []delegation.Coin{moved}, r.txs, template.Fee{Dust: 330},
		r.batchCosigner.PubKey(), nil,
	)
	require.ErrorContains(t, err, "differs from its source output")
	wrong := r.inputs[0]
	wrong.Tapscripts = nil
	_, err = BuildIntent(
		r.inst, []delegation.Input{wrong}, []delegation.Coin{r.coin}, r.txs,
		template.Fee{Dust: 330}, r.batchCosigner.PubKey(), nil,
	)
	require.ErrorIs(t, err, ErrBadTx)
	require.ErrorContains(t, err, "not in the registered tree")
}

func TestIntentForfeitSpendsTheVtxoIntoItsBatchConnector(t *testing.T) {
	r := newRenewal(t, 1000)
	in, err := r.intent(template.Fee{Dust: 330})
	require.NoError(t, err)
	b := newBatch(t, []*wire.TxOut{in.Outputs[0]}, 2)
	assigned := b.ConnectorTree.Leaves()[1]

	forfeits, err := in.Forfeits(
		map[string]*psbt.Packet{
			"someone else": b.ConnectorTree.Leaves()[0], r.coin.Outpoint: assigned,
		},
		b.forfeitScript,
	)
	require.NoError(t, err)
	require.Len(t, forfeits, 1)
	forfeit, err := psbt.NewFromRawBytes(strings.NewReader(forfeits[0]), true)
	require.NoError(t, err)
	require.Equal(t, r.coin.Outpoint, forfeit.UnsignedTx.TxIn[0].PreviousOutPoint.String())
	connector := assigned.UnsignedTx
	require.Equal(t, connector.TxHash(), forfeit.UnsignedTx.TxIn[1].PreviousOutPoint.Hash)
	require.Equal(t, b.forfeitScript, forfeit.UnsignedTx.TxOut[0].PkScript)
	require.Equal(t, in.Tx.Inputs[0].TaprootLeafScript, forfeit.Inputs[0].TaprootLeafScript)
	require.Empty(t, forfeit.Inputs[1].TaprootLeafScript)
	require.Zero(t, forfeit.UnsignedTx.LockTime, "a leaf without a locktime")
	require.Equal(t, uint32(wire.MaxTxInSequenceNum), forfeit.UnsignedTx.TxIn[0].Sequence)

	_, err = in.Forfeits(nil, b.forfeitScript)
	require.ErrorContains(t, err, "connector is missing for vtxo "+r.coin.Outpoint)
	_, err = in.Forfeits(map[string]*psbt.Packet{r.coin.Outpoint: nil}, b.forfeitScript)
	require.ErrorContains(t, err, "connector is missing for vtxo "+r.coin.Outpoint)
	anchorOnly := &psbt.Packet{UnsignedTx: wire.NewMsgTx(3)}
	_, err = in.Forfeits(map[string]*psbt.Packet{r.coin.Outpoint: anchorOnly}, b.forfeitScript)
	require.ErrorContains(t, err, "connector not found")
}

func TestBuildIntentLocksTheProofAtTheLeafLocktime(t *testing.T) {
	c := newVHTLC(t, refundProofDoc(t))
	in, err := c.intent(template.Fee{Dust: 330})
	require.NoError(t, err)
	require.Equal(t, refundLocktime, in.Tx.UnsignedTx.LockTime)

	proof, err := psbt.NewFromRawBytes(strings.NewReader(in.Proof), true)
	require.NoError(t, err)
	require.Equal(t, refundLocktime, proof.UnsignedTx.LockTime)
	for _, txin := range proof.UnsignedTx.TxIn {
		require.Equal(t, uint32(wire.MaxTxInSequenceNum-1), txin.Sequence)
	}
	signProof(t, proof, c.operator, c.emulator)
	signed, err := proof.B64Encode()
	require.NoError(t, err)
	require.NoError(t, intent.Verify(signed, in.Message, nil))
	final, err := intent.Proof{Packet: *proof}.FinalizeAndExtract()
	require.NoError(t, err)
	fetcher, err := txutils.GetPrevOutputFetcher(proof)
	require.NoError(t, err)
	for i, txin := range final.TxIn {
		prevout := fetcher.FetchPrevOutput(txin.PreviousOutPoint)
		engine, err := txscript.NewEngine(
			prevout.PkScript, final, i, txscript.StandardVerifyFlags, nil,
			txscript.NewTxSigHashes(final, fetcher), prevout.Value, fetcher,
		)
		require.NoError(t, err)
		require.NoError(t, engine.Execute(), "input %d", i)
	}
}

func TestBoardingIntentSpendsOnchainInputAndNeedsNoForfeit(t *testing.T) {
	b := newBoarding(t)
	in, err := b.intent(template.Fee{Dust: 330})
	require.NoError(t, err)
	require.Equal(t, []bool{true}, in.boarding)
	require.Equal(t, int64(20_000), in.Outputs[0].Value)

	forfeits, err := in.Forfeits(nil, nil)
	require.NoError(t, err)
	require.Empty(t, forfeits, "a boarding input has no forfeit")
}

func TestForfeitsSkipTheBoardingInputs(t *testing.T) {
	r := newRenewal(t, 1000)
	in, err := r.intent(template.Fee{Dust: 330})
	require.NoError(t, err)
	b := newBatch(t, []*wire.TxOut{in.Outputs[0]}, 1)

	mixed := *in
	unsigned := wire.NewMsgTx(3)
	unsigned.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: 9}})
	unsigned.AddTxIn(in.Tx.UnsignedTx.TxIn[0])
	tx, err := psbt.NewFromUnsignedTx(unsigned)
	require.NoError(t, err)
	tx.Inputs[1] = in.Tx.Inputs[0]
	mixed.Tx, mixed.boarding = tx, []bool{true, false}

	forfeits, err := mixed.Forfeits(
		map[string]*psbt.Packet{r.coin.Outpoint: b.ConnectorTree.Leaves()[0]}, b.forfeitScript,
	)
	require.NoError(t, err)
	require.Len(t, forfeits, 1)
	forfeit, err := psbt.NewFromRawBytes(strings.NewReader(forfeits[0]), true)
	require.NoError(t, err)
	require.Equal(
		t, r.coin.Outpoint, forfeit.UnsignedTx.TxIn[0].PreviousOutPoint.String(),
		"the vtxo, not the boarding input",
	)
	_, err = mixed.Forfeits(nil, b.forfeitScript)
	require.ErrorContains(t, err, "connector is missing for vtxo "+r.coin.Outpoint)
}

func TestForfeitsLockAtTheLeafLocktime(t *testing.T) {
	c := newVHTLC(t, refundProofDoc(t))
	in, err := c.intent(template.Fee{Dust: 330})
	require.NoError(t, err)
	b := newBatch(t, in.Outputs, 1)

	forfeits, err := in.Forfeits(
		map[string]*psbt.Packet{c.coin.Outpoint: b.ConnectorTree.Leaves()[0]}, b.forfeitScript,
	)
	require.NoError(t, err)
	require.Len(t, forfeits, 1)
	forfeit, err := psbt.NewFromRawBytes(strings.NewReader(forfeits[0]), true)
	require.NoError(t, err)
	require.Equal(t, refundLocktime, forfeit.UnsignedTx.LockTime)
	require.Equal(t, uint32(wire.MaxTxInSequenceNum-1), forfeit.UnsignedTx.TxIn[0].Sequence)
}

func TestForfeitsSkipTheSweptInputs(t *testing.T) {
	r := newRenewal(t, 1000)
	in, err := r.intent(template.Fee{Dust: 330})
	require.NoError(t, err)
	_, err = in.Forfeits(nil, nil)
	require.ErrorContains(t, err, "connector is missing for vtxo "+r.coin.Outpoint)

	in.swept = []bool{true}
	forfeits, err := in.Forfeits(nil, nil)
	require.NoError(t, err)
	require.Empty(t, forfeits, "arkd recovers a swept vtxo without a forfeit")
}

func TestBoardingCommitment(t *testing.T) {
	b := newBoarding(t)
	in, err := b.intent(template.Fee{Dust: 330})
	require.NoError(t, err)
	preimage := wire.TxWitness{{1}}
	require.NoError(t, txutils.SetArkPsbtField(in.Tx, 0, txutils.ConditionWitnessField, preimage))
	r := newRenewal(t, 1000)
	vtxo, err := r.intent(template.Fee{Dust: 330})
	require.NoError(t, err)

	t.Run("carries the leaf, prevout and condition of the boarding input", func(t *testing.T) {
		got, err := in.BoardingCommitment(commitmentOf(t, in.Tx))
		require.NoError(t, err)
		tx, err := psbt.NewFromRawBytes(strings.NewReader(got), true)
		require.NoError(t, err)
		require.Empty(t, tx.Inputs[0].TaprootLeafScript, "arkd's input is not the intent's")
		require.Equal(t, in.Tx.Inputs[0].TaprootLeafScript, tx.Inputs[1].TaprootLeafScript)
		require.Equal(t, in.Tx.Inputs[0].WitnessUtxo, tx.Inputs[1].WitnessUtxo)
		witness, err := txutils.GetArkPsbtConditionWitness(tx, 1)
		require.NoError(t, err)
		require.Equal(t, preimage, witness)
	})

	t.Run("is empty for an intent without a boarding input", func(t *testing.T) {
		got, err := vtxo.BoardingCommitment(commitmentOf(t, vtxo.Tx))
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("skips the vtxo of an intent that also boards", func(t *testing.T) {
		unsigned := wire.NewMsgTx(3)
		unsigned.AddTxIn(vtxo.Tx.UnsignedTx.TxIn[0])
		unsigned.AddTxIn(in.Tx.UnsignedTx.TxIn[0])
		tx, err := psbt.NewFromUnsignedTx(unsigned)
		require.NoError(t, err)
		tx.Inputs[0], tx.Inputs[1] = vtxo.Tx.Inputs[0], in.Tx.Inputs[0]
		mixed := Intent{Tx: tx, boarding: []bool{false, true}}

		got, err := mixed.BoardingCommitment(commitmentOf(t, in.Tx))
		require.NoError(t, err)
		commitment, err := psbt.NewFromRawBytes(strings.NewReader(got), true)
		require.NoError(t, err)
		require.Equal(t, in.Tx.Inputs[0].TaprootLeafScript, commitment.Inputs[1].TaprootLeafScript)
		require.Equal(t, in.Tx.Inputs[0].WitnessUtxo, commitment.Inputs[1].WitnessUtxo)
		witness, err := txutils.GetArkPsbtConditionWitness(commitment, 1)
		require.NoError(t, err)
		require.Equal(t, preimage, witness)
	})

	fixtures := []struct {
		name       string
		commitment string
		want       string
	}{
		{name: "not a psbt", commitment: "nope", want: "commitment tx"},
		{
			name:       "a commitment without the boarding input",
			commitment: mustEncode(t, vtxo.Tx), want: "omits boarding input",
		},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			_, err := in.BoardingCommitment(f.commitment)
			require.ErrorContains(t, err, f.want)
		})
	}
}

func TestAssetPacketInputsShiftWithTheIntentMessageInput(t *testing.T) {
	id := asset.AssetId{}
	id.Txid[0] = 7
	group, err := asset.NewAssetGroup(
		&id, nil, []asset.AssetInput{{Type: asset.AssetInputTypeLocal, Vin: 0, Amount: 5}},
		[]asset.AssetOutput{{Type: asset.AssetOutputTypeLocal, Vout: 0, Amount: 5}}, nil,
	)
	require.NoError(t, err)
	packet, err := asset.NewPacket([]asset.AssetGroup{*group})
	require.NoError(t, err)
	shifted, err := shiftInputs(extension.Extension{packet}, 1)
	require.NoError(t, err)
	require.Equal(t, uint16(1), shifted.GetAssetPacket()[0].Inputs[0].Vin)
	require.Equal(t, uint16(0), shifted.GetAssetPacket()[0].Outputs[0].Vout, "outputs stay")
}

type funded struct {
	inst                              *template.Instance
	inputs                            []delegation.Input
	coin                              delegation.Coin
	source                            *wire.MsgTx
	txs                               map[string]*wire.MsgTx
	operator, emulator, batchCosigner *btcec.PrivateKey
}

func fund(inst *template.Instance, amount int64, onchain bool) funded {
	source := wire.NewMsgTx(3)
	source.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: 1}})
	source.AddTxOut(wire.NewTxOut(amount, inst.PkScript(0)))
	pkScript := hex.EncodeToString(inst.PkScript(0))
	return funded{
		inst: inst,
		inputs: []delegation.Input{
			{Onchain: onchain, Script: pkScript, Tapscripts: inst.Tapscripts(0)},
		},
		coin: delegation.Coin{
			Outpoint: source.TxHash().String() + ":0", DelegationID: 1, Script: pkScript,
			Amount: uint64(amount), Onchain: onchain, Due: now, Status: delegation.Present,
		},
		source: source,
		txs:    map[string]*wire.MsgTx{source.TxHash().String(): source},
	}
}

func (f funded) intent(fee template.Fee, swept ...bool) (*Intent, error) {
	return BuildIntent(
		f.inst, f.inputs, []delegation.Coin{f.coin}, f.txs, fee, f.batchCosigner.PubKey(), swept,
	)
}

func newRenewal(t *testing.T, maxFee int64) funded {
	t.Helper()
	operator, emulator, batchCosigner, owner := testKey(1), testKey(2), testKey(3), testKey(4)
	inst := instantiateWith(t, templates.EmulatorTemplates["renew.json"], map[string][]byte{
		"owner": owner.PubKey().SerializeCompressed(), "exit_delay": scriptNum(1<<22 | 1),
		"renewal_window": scriptNum(1024), "max_fee": scriptNum(maxFee),
	}, template.Keys{
		Operator: operator.PubKey(), Emulator: emulator.PubKey(),
		BatchCosigner: batchCosigner.PubKey(),
	})
	f := fund(inst, 10_000, false)
	f.inputs[0].Name = "funds"
	f.coin.ExpiresAt, f.coin.CreatedAt = now.Add(500e9), now.Add(-3600e9)
	f.operator, f.emulator, f.batchCosigner = operator, emulator, batchCosigner
	return f
}

func newBoarding(t *testing.T) funded {
	t.Helper()
	operator, emulator, batchCosigner, owner := testKey(1), testKey(2), testKey(3), testKey(4)
	inst := instantiateWith(t, templates.EmulatorTemplates["board.json"], map[string][]byte{
		"owner": owner.PubKey().
			SerializeCompressed(),
		"boarding_exit_delay": scriptNum(1<<22 | 2),
		"exit_delay":          scriptNum(1<<22 | 1),
		"renewal_window":      scriptNum(1024),
		"max_fee":             scriptNum(1000),
	}, template.Keys{
		Operator: operator.PubKey(), Emulator: emulator.PubKey(),
		BatchCosigner: batchCosigner.PubKey(),
	})
	f := fund(inst, 20_000, true)
	f.inputs[0].Name = "deposit"
	f.coin.Height, f.coin.Confirmations = 100, 1
	f.operator, f.emulator, f.batchCosigner = operator, emulator, batchCosigner
	return f
}

// testBatch is a commitment tx and the connector tree of a batch.
type testBatch struct {
	CommitmentTx  string
	ConnectorTree *tree.TxTree
	forfeitScript []byte
}

func newBatch(t *testing.T, outputs []*wire.TxOut, connectors int) testBatch {
	t.Helper()
	forfeit := testKey(5).PubKey()
	forfeitScript, err := txscript.PayToTaprootScript(forfeit)
	require.NoError(t, err)
	expiry := arklib.RelativeLocktime{Type: arklib.LocktimeTypeSecond, Value: 1024}
	sweepRoot := sweepTapTreeRoot(t, forfeit, expiry)
	batchCosigner := hex.EncodeToString(testKey(3).PubKey().SerializeCompressed())

	leaves := make([]tree.Leaf, len(outputs))
	for i, out := range outputs {
		leaves[i] = tree.Leaf{
			Outputs: []tree.LeafOutput{
				{Amount: uint64(out.Value), Script: hex.EncodeToString(out.PkScript)},
			},
			CosignersPublicKeys: []string{batchCosigner},
		}
	}
	connectorLeaves := make([]tree.Leaf, connectors)
	for i := range connectorLeaves {
		connectorLeaves[i] = tree.Leaf{
			Outputs: []tree.LeafOutput{
				{Amount: 330, Script: hex.EncodeToString(forfeitScript)},
			},
			CosignersPublicKeys: []string{hex.EncodeToString(forfeit.SerializeCompressed())},
		}
	}
	batchScript, batchAmount, err := tree.BuildBatchOutput(leaves, sweepRoot)
	require.NoError(t, err)
	tx := wire.NewMsgTx(3)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 7}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(batchAmount, batchScript))
	connectorAmount := int64(0)
	if connectors > 0 {
		var connectorScript []byte
		connectorScript, connectorAmount, err = tree.BuildConnectorOutput(connectorLeaves)
		require.NoError(t, err)
		tx.AddTxOut(wire.NewTxOut(connectorAmount, connectorScript))
	}
	commitment, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)
	for i := range commitment.Inputs {
		commitment.Inputs[i].WitnessUtxo = wire.NewTxOut(batchAmount+connectorAmount, forfeitScript)
	}

	txid := tx.TxHash()
	b := testBatch{CommitmentTx: mustEncode(t, commitment), forfeitScript: forfeitScript}
	if connectors > 0 {
		b.ConnectorTree, err = tree.BuildConnectorTree(
			&wire.OutPoint{Hash: txid, Index: 1}, connectorLeaves,
		)
		require.NoError(t, err)
	}
	return b
}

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

func mustEncode(t *testing.T, p *psbt.Packet) string {
	t.Helper()
	out, err := p.B64Encode()
	require.NoError(t, err)
	return out
}

func sweepTapTreeRoot(
	t *testing.T, forfeitKey *btcec.PublicKey, expiry arklib.RelativeLocktime,
) []byte {
	t.Helper()
	sweep, err := (&script.CSVMultisigClosure{
		MultisigClosure: script.MultisigClosure{PubKeys: []*btcec.PublicKey{forfeitKey}},
		Locktime:        expiry,
	}).Script()
	require.NoError(t, err)
	root := txscript.AssembleTaprootScriptTree(txscript.NewBaseTapLeaf(sweep)).RootNode.TapHash()
	return root.CloneBytes()
}

func instantiateWith(
	t *testing.T, doc []byte, variables map[string][]byte, keys template.Keys,
) *template.Instance {
	t.Helper()
	tmpl, err := template.Parse(doc, artifactDocs())
	require.NoError(t, err)
	inst, err := tmpl.Instantiate(template.Context{Keys: keys, Variables: variables})
	require.NoError(t, err)
	return inst
}

func artifactDocs() map[string][]byte {
	docs := map[string][]byte{}
	for _, a := range templates.EmulatorArtifacts {
		if parsed, err := artifact.Parse(a); err == nil {
			docs[parsed.ID()] = a
		}
	}
	return docs
}

func scriptNum(n int64) []byte {
	b, _ := arkade.BigNumFromInt64(n).Bytes()
	return b
}

func testKey(scalar uint32) *btcec.PrivateKey {
	var s btcec.ModNScalar
	s.SetInt(scalar)
	return btcec.PrivKeyFromScalar(&s)
}

func refundProofDoc(t *testing.T) []byte {
	t.Helper()
	var doc map[string]any
	require.NoError(t, json.Unmarshal(fixture(t, "vhtlc_refund.json"), &doc))
	doc["type"] = "proof"
	delete(doc, "packets")
	delete(doc["outputs"].([]any)[0].(map[string]any), "index")
	out, err := json.Marshal(doc)
	require.NoError(t, err)
	return out
}

func signProof(t *testing.T, proof *psbt.Packet, operator, emulator *btcec.PrivateKey) {
	t.Helper()
	packet, err := arkade.FindEmulatorPacket(proof.UnsignedTx)
	require.NoError(t, err)
	tweaked := arkade.ComputeArkadeScriptPrivateKey(
		emulator, arkade.ArkadeScriptHash(packet[0].Script),
	)
	fetcher, err := txutils.GetPrevOutputFetcher(proof)
	require.NoError(t, err)
	hashes := txscript.NewTxSigHashes(proof.UnsignedTx, fetcher)
	for i := range proof.Inputs {
		in := &proof.Inputs[i]
		leaf := txscript.NewBaseTapLeaf(in.TaprootLeafScript[0].Script)
		sighash, err := txscript.CalcTapscriptSignaturehash(
			hashes, txscript.SigHashDefault, proof.UnsignedTx, i, fetcher, leaf,
		)
		require.NoError(t, err)
		hash := leaf.TapHash()
		for _, key := range []*btcec.PrivateKey{operator, tweaked} {
			sig, err := schnorr.Sign(key, sighash)
			require.NoError(t, err)
			in.TaprootScriptSpendSig = append(in.TaprootScriptSpendSig, &psbt.TaprootScriptSpendSig{
				XOnlyPubKey: schnorr.SerializePubKey(key.PubKey()), LeafHash: hash[:],
				Signature: sig.Serialize(), SigHash: txscript.SigHashDefault,
			})
		}
	}
}
