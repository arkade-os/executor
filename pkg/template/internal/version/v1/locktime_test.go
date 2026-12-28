package v1

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/arkade-os/executor/pkg/template/internal/asm"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/arkade-os/executor/pkg/template/internal/failure"
	"github.com/arkade-os/executor/pkg/template/internal/model"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func TestLocktimeNotOnBoarding(t *testing.T) {
	fixtures := []struct {
		name    string
		edit    func(map[string]any)
		refused string
	}{
		{name: "a virtual spend", edit: func(map[string]any) {}},
		{name: "a proof spending a vtxo", edit: releaseProof},
		{
			name: "a proof spending a boarding output",
			edit: func(m map[string]any) {
				releaseProof(m)
				m["inputs"].([]any)[0].(map[string]any)["type"] = "onchain"
			},
			refused: "arkd's commitment transaction does not set",
		},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			_, err := Parse(edited(t, []byte(releaseDoc), f.edit), nil)
			if f.refused == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, failure.ErrUnsupported)
			require.ErrorContains(t, err, f.refused)
		})
	}
}

func TestOfflineSigners(t *testing.T) {
	const (
		emulated = "<SERVER_KEY> OP_CHECKSIGVERIFY <EMULATOR_KEY:renew> OP_CHECKSIG"
		signed   = "<OPERATOR_KEY:renew> OP_CHECKSIG"
	)
	fixtures := []struct {
		name                         string
		leaf                         string
		directOnchain                bool
		arkdTweaked, emulatorTweaked bool
		refused                      string
	}{
		{name: "a standalone emulator next to arkd", leaf: emulated, emulatorTweaked: true},
		{name: "arkd's tweaked key alone", leaf: signed, arkdTweaked: true},
		{
			name: "arkd's key next to its tweaked key", arkdTweaked: true,
			leaf: "<SERVER_KEY> OP_CHECKSIGVERIFY <OPERATOR_KEY:renew> OP_CHECKSIG",
		},
		{
			name: "arkd settles no leaf of a standalone emulator alone",
			leaf: "<EMULATOR_KEY:renew> OP_CHECKSIG", refused: "arkd signs no key of the leaf",
		},
		{
			name: "a standalone emulator signs a bitcoin tx alone", directOnchain: true,
			leaf: "<EMULATOR_KEY:renew> OP_CHECKSIG", emulatorTweaked: true,
		},
		{
			name: "arkd cosigns a bitcoin tx it emulates", leaf: signed, directOnchain: true,
			arkdTweaked: true,
		},
		{
			name: "arkd's plain key signs no bitcoin tx", leaf: emulated, directOnchain: true,
			refused: "signer <SERVER_KEY> is not available offline",
		},
		{
			name:    "an owner never signs offline",
			leaf:    "<owner> OP_CHECKSIGVERIFY <SERVER_KEY> OP_CHECKSIG",
			refused: "signer <owner> is not available offline",
		},
		{name: "a checksig needs a key", leaf: "OP_CHECKSIG", refused: "checksig has no key"},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			arkd, emulator, err := offlineSigners(strings.Fields(f.leaf), f.directOnchain)
			if f.refused == "" {
				require.NoError(t, err)
				require.Equal(t, f.arkdTweaked, arkd)
				require.Equal(t, f.emulatorTweaked, emulator)
				return
			}
			require.ErrorIs(t, err, failure.ErrUnsupported)
			require.ErrorContains(t, err, f.refused)
		})
	}
}

func TestLocktimeFromLeaf(t *testing.T) {
	tmpl := parseDoc(t, []byte(releaseDoc))
	inst := releaseWatch(t, tmpl, 200)
	lt, ok := inst.Locktime(0)
	require.True(t, ok)
	require.Equal(t, arklib.AbsoluteLocktime(200), lt)
	require.False(t, lt.IsSeconds())

	lt, ok = releaseWatch(t, tmpl, 1_800_000_000).Locktime(0)
	require.True(t, ok)
	require.True(t, lt.IsSeconds())

	minimal, err := parseFixture(t, "minimal.json").Instantiate(model.Context{Keys: testKeys(t)})
	require.NoError(t, err)
	_, ok = minimal.Locktime(0)
	require.False(t, ok, "no CLTV leaf, no locktime")
}

func TestLocktimeNeedsCLTVClosure(t *testing.T) {
	notClosure := func(m map[string]any) {
		releaseLeaf(m)["asm"] = []any{
			"<lock>", "OP_CHECKLOCKTIMEVERIFY", "OP_DROP", "<OPERATOR_KEY>", "OP_CHECKSIGVERIFY",
			"1",
		}
	}
	fixtures := []struct {
		name string
		edit func(map[string]any)
	}{
		{name: "virtual", edit: notClosure},
		{name: "proof", edit: func(m map[string]any) { notClosure(m); releaseProof(m) }},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			doc := edited(t, []byte(releaseDoc), f.edit)
			_, err := parseDoc(t, doc).Instantiate(releaseContext(t, 200))
			require.ErrorIs(t, err, failure.ErrUnsupported)
			require.ErrorContains(t, err, "CLTV multisig closure")
		})
	}
}

func TestInstantiateRefusesMixedLocktimes(t *testing.T) {
	doc := edited(t, []byte(releaseDoc), func(m map[string]any) {
		in := m["inputs"].([]any)[0].(map[string]any)
		second := maps.Clone(in)
		second["name"] = "coin2"
		second["contract"] = map[string]any{
			"definition": in["contract"].(map[string]any)["definition"],
			"arguments":  map[string]any{"owner": "<owner>", "lock": "<lock2>"},
		}
		m["inputs"] = append(m["inputs"].([]any), second)
		m["variables"].(map[string]any)["lock2"] = "int"
		m["outputs"] = append(m["outputs"].([]any), map[string]any{
			"name":    "paid2",
			"index":   1,
			"value":   map[string]any{"from": "coin2"},
			"locking": "5120<dest>",
		})
		m["packets"] = map[string]any{"output_index": 2}
	})
	tmpl := parseDoc(t, doc)
	sources := func(lock, lock2 int64) []*model.Source {
		a, b := sourceWith(t, 100_000), sourceWith(t, 100_000)
		lockTo(a, releaseWatch(t, parseDoc(t, []byte(releaseDoc)), lock).PkScript(0))
		lockTo(b, releaseWatch(t, parseDoc(t, []byte(releaseDoc)), lock2).PkScript(0))
		return []*model.Source{a, b}
	}
	c := releaseContext(t, 200)
	c.Variables["lock2"], c.Sources = asm.ScriptNum(300), sources(200, 300)
	_, err := tmpl.Instantiate(c)
	require.NoError(t, err, "two heights")

	c.Variables["lock2"], c.Sources = asm.ScriptNum(1_800_000_000), sources(200, 1_800_000_000)
	_, err = tmpl.Instantiate(c)
	require.ErrorIs(t, err, failure.ErrUnsupported)
	require.ErrorContains(t, err, "mix block heights and timestamps")
}

func TestDueAtWaitsForTimestampLocktime(t *testing.T) {
	now := time.Unix(1_790_000_000, 0)
	tmpl := parseDoc(t, []byte(releaseDoc))
	coin := sourceWith(t, 100_000)

	require.Equal(
		t, time.Unix(1_800_000_000, 0), releaseWatch(t, tmpl, 1_800_000_000).DueAt(0, coin, now),
	)
	require.Equal(
		t, now, releaseWatch(t, tmpl, 1_700_000_000).DueAt(0, coin, now),
		"a past locktime changes nothing",
	)
	require.Equal(
		t, now, releaseWatch(t, tmpl, 200).DueAt(0, coin, now), "a height is the caller's to check",
	)
}

func TestBuildSetsLocktime(t *testing.T) {
	fixtures := []struct {
		name      string
		doc       []byte
		variables map[string][]byte
		locktime  uint32
		sequence  uint32
	}{
		{
			name: "virtual", doc: []byte(releaseDoc), locktime: 200,
			sequence: wire.MaxTxInSequenceNum - 1,
		},
		{
			name: "proof", doc: edited(t, []byte(releaseDoc), releaseProof), locktime: 200,
			sequence: wire.MaxTxInSequenceNum - 1,
		},
		{
			name: "onchain, stated by variables",
			doc: edited(t, []byte(releaseDoc), func(m map[string]any) {
				m["type"] = "onchain"
				vars := m["variables"].(map[string]any)
				vars["after"], vars["wait"] = "int", "int"
				m["locktime"] = "<after>"
				m["inputs"].([]any)[0].(map[string]any)["sequence"] = "<wait>"
				m["fees"] = map[string]any{"from": "coin", "max": 1000}
			}),
			variables: map[string][]byte{"after": asm.ScriptNum(300), "wait": asm.ScriptNum(144)},
			locktime:  300, sequence: 144,
		},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			tmpl := parseDoc(t, f.doc)
			c := releaseContext(t, 200)
			maps.Copy(c.Variables, f.variables)
			watch, err := tmpl.Instantiate(c)
			require.NoError(t, err)
			src := sourceWith(t, 100_000)
			lockTo(src, watch.PkScript(0))
			c.Sources = []*model.Source{src}
			inst, err := tmpl.Instantiate(c)
			require.NoError(t, err)

			act, err := inst.Build([]*model.Source{src}, model.Fee{Dust: 330, Onchain: onchainFee})
			require.NoError(t, err)
			require.Equal(t, f.locktime, act.Tx.UnsignedTx.LockTime)
			require.Equal(t, f.sequence, act.Tx.UnsignedTx.TxIn[0].Sequence)
		})
	}
}

// releaseDoc pays its coin to dest once lock is reached, without any owner signature.
const releaseDoc = `{
  "format": "template/v1",
  "type": "virtual",
  "variables": {"owner": "pubkey", "lock": "int", "dest": "bytes32"},
  "inputs": [
    {
      "name": "coin",
      "contract": {
        "definition": {
          "contractName": "Release",
          "constructorInputs": [{"name": "owner", "type": "pubkey"}, {"name": "lock", "type": "int"}],
          "structs": [],
          "functions": [
            {
              "name": "exit",
              "leaves": [
                {
                  "name": "exit",
                  "asm": ["4194306", "OP_CHECKSEQUENCEVERIFY", "OP_DROP", "<owner>", "OP_CHECKSIG"],
                  "witness": [{"name": "ownerSig", "type": "signature", "encoding": "schnorr-64"}]
                }
              ]
            },
            {
              "name": "release",
              "arkade": {"inputs": [], "asm": ["1"]},
              "leaves": [
                {
                  "name": "release",
                  "asm": [
                    "<lock>",
                    "OP_CHECKLOCKTIMEVERIFY",
                    "OP_DROP",
                    "<OPERATOR_KEY>",
                    "OP_CHECKSIGVERIFY",
                    "<EMULATOR_KEY:release>",
                    "OP_CHECKSIG"
                  ],
                  "witness": [
                    {"name": "operatorSig", "type": "signature", "encoding": "schnorr-64", "injected": true},
                    {"name": "emulatorSig", "type": "signature", "encoding": "schnorr-64", "injected": true}
                  ]
                }
              ]
            }
          ]
        },
        "arguments": {"owner": "<owner>", "lock": "<lock>"}
      },
      "spend": {"function": "release", "leaf": "release"}
    }
  ],
  "outputs": [{"name": "paid", "index": 0, "value": {"from": "coin"}, "locking": "5120<dest>"}],
  "packets": {"output_index": 1}
}`

func releaseContext(t *testing.T, lock int64) model.Context {
	t.Helper()
	return model.Context{Keys: testKeys(t), Variables: map[string][]byte{
		"owner": testKey(
			t, 2,
		).SerializeCompressed(),
		"lock": asm.ScriptNum(lock),
		"dest": schnorr.SerializePubKey(testKey(t, 4)),
	}}
}

func releaseWatch(t *testing.T, tmpl *Template, lock int64) *Instance {
	t.Helper()
	inst, err := tmpl.Instantiate(releaseContext(t, lock))
	require.NoError(t, err)
	return inst
}

func releaseLeaf(m map[string]any) map[string]any {
	def := m["inputs"].([]any)[0].(map[string]any)["contract"].(map[string]any)["definition"].(map[string]any)
	return def["functions"].([]any)[1].(map[string]any)["leaves"].([]any)[0].(map[string]any)
}

func releaseProof(m map[string]any) {
	m["type"] = "proof"
	delete(m["outputs"].([]any)[0].(map[string]any), "index")
	delete(m, "packets")
}
