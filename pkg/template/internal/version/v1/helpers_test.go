package v1

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/arkade-os/arkd/pkg/ark-lib/extension"
	"github.com/arkade-os/executor/pkg/template/artifact"
	"github.com/arkade-os/executor/pkg/template/internal/failure"
	"github.com/arkade-os/executor/pkg/template/internal/jcs"
	"github.com/arkade-os/executor/pkg/template/internal/model"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func Parse(raw []byte, artifacts map[string][]byte) (*Template, error) {
	d, err := decode(raw)
	if err != nil {
		return nil, err
	}
	parsed := map[string]*artifact.Artifact{}
	for _, id := range d.ArtifactIDs() {
		doc, ok := artifacts[id]
		if !ok {
			continue
		}
		if parsed[id], err = artifact.Parse(doc); err != nil {
			return nil, fmt.Errorf("%w: artifact %s: %w", failure.ErrInvalidTemplate, id, err)
		}
	}
	return Compile(d, parsed)
}

func ArtifactIDs(raw []byte) ([]string, error) {
	d, err := decode(raw)
	if err != nil {
		return nil, err
	}
	return d.ArtifactIDs(), nil
}

type parsedArtifact struct {
	ID         string
	Definition artifact.Definition
}

func ParseArtifact(raw []byte) (*parsedArtifact, error) {
	a, err := artifact.Parse(raw)
	if err != nil {
		return nil, err
	}
	return &parsedArtifact{ID: a.ID(), Definition: a.Definition()}, nil
}

func decode(raw []byte) (*Document, error) {
	v, err := jcs.Decode(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", failure.ErrInvalidTemplate, err)
	}
	return DecodeValue(v)
}

func fixture(t testing.TB, name string) []byte {
	t.Helper()
	defaults := filepath.Join("..", "..", "..", "..", "..", "templates")
	for _, dir := range []string{
		filepath.Join("..", "..", "..", "testdata"), filepath.Join(defaults, "emulator"), defaults,
	} {
		doc, err := os.ReadFile(filepath.Join(dir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		require.NoError(t, err)
		return doc
	}
	require.Fail(t, "no fixture "+name)
	return nil
}

func edited(t *testing.T, doc []byte, edit func(map[string]any)) []byte {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(doc, &m))
	edit(m)
	out, err := json.Marshal(m)
	require.NoError(t, err)
	return out
}

func artifacts(t testing.TB) map[string][]byte {
	t.Helper()
	var paths []string
	for _, dir := range []string{
		filepath.Join("..", "..", "..", "testdata"),
		filepath.Join("..", "..", "..", "..", "..", "templates", "emulator"),
		filepath.Join("..", "..", "..", "..", "..", "templates", "compiler-0.2"),
		filepath.Join("..", "..", "..", "..", "..", "templates"),
	} {
		found, err := filepath.Glob(filepath.Join(dir, "artifacts", "*.json"))
		require.NoError(t, err)
		paths = append(paths, found...)
	}
	docs := map[string][]byte{}
	for _, p := range paths {
		doc, err := os.ReadFile(p)
		require.NoError(t, err)
		if a, err := ParseArtifact(doc); err == nil {
			docs[a.ID] = doc
		}
	}
	return docs
}

func parseDoc(t *testing.T, doc []byte) *Template {
	t.Helper()
	tmpl, err := Parse(doc, nil)
	require.NoError(t, err)
	return tmpl
}

func parseFixture(t *testing.T, name string) *Template {
	t.Helper()
	tmpl, err := Parse(fixture(t, name), artifacts(t))
	require.NoError(t, err)
	return tmpl
}

func testKey(t testing.TB, n int) *btcec.PublicKey {
	t.Helper()
	var b [32]byte
	b[31] = byte(n)
	_, pub := btcec.PrivKeyFromBytes(b[:])
	return pub
}

func testKeys(t testing.TB) model.Keys {
	t.Helper()
	return model.Keys{
		Operator: testKey(t, 1), Emulator: testKey(t, 3), BatchCosigner: testKey(t, 1),
	}
}

func sourceWith(t testing.TB, amount int64, pkts ...extension.Packet) *model.Source {
	t.Helper()
	tx := wire.NewMsgTx(3)
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: 1}})
	tx.AddTxOut(wire.NewTxOut(amount, append([]byte{0x51, 0x20}, bytes.Repeat([]byte{1}, 32)...)))
	if len(pkts) > 0 {
		out, err := extension.Extension(pkts).TxOut()
		require.NoError(t, err)
		tx.AddTxOut(out)
	}
	return &model.Source{Outpoint: wire.OutPoint{Hash: tx.TxHash()}, Tx: tx, Amount: uint64(amount)}
}

func lockTo(src *model.Source, script []byte) {
	src.Tx.TxOut[0].PkScript = script
	src.Outpoint.Hash = src.Tx.TxHash()
}

func coin(t *testing.T, amount uint64, assets ...model.Asset) *model.Source {
	t.Helper()
	src := sourceWith(t, int64(amount))
	src.Assets = assets
	return src
}

func assetID(n int) []byte { return bytes.Repeat([]byte{byte(n)}, 34) }
