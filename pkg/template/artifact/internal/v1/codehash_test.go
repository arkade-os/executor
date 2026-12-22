package v1

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/arkade-os/executor/pkg/template/internal/failure"
)

const hashedDoc = `{"contractName":"C",
"structs":[{"name":"Limits","fields":[{"name":"max","type":"int"}]}],
"constructorInputs":[{"name":"owner","type":"pubkey"},{"name":"limits","type":"Limits"},{"name":"delay","type":"int"}],
"functions":[{"name":"spend","arkade":{"inputs":[{"name":"amount","type":"int"}],"asm":["<limits.max>","OP_LESSTHANOREQUAL"]},
"leaves":[{"name":"coop","witness":[{"name":"sig","type":"signature","encoding":"schnorr-64","injected":true}],
"asm":["<owner>","OP_CHECKSIGVERIFY","<OPERATOR_KEY:spend>","OP_CHECKSIG"]}]},
{"name":"leave","leaves":[{"name":"leave","witness":[{"name":"ownerSig","type":"signature","encoding":"schnorr-64"}],
"asm":["<delay>","OP_CHECKSEQUENCEVERIFY","OP_DROP","<owner>","OP_CHECKSIGVERIFY","<OPERATOR_KEY>","OP_CHECKSIG"]}]}]}`

func TestCodeHash(t *testing.T) {
	t.Run("matches the compiler", func(t *testing.T) {
		paths := []string{
			"../../../testdata/artifacts/literal_children_0.2.0.compiler.json",
			"../../../testdata/artifacts/literal_children2_0.2.0.compiler.json",
			"../../../testdata/artifacts/abstract_private_tweak_0.3.0.compiler.json",
		}
		for _, defaults := range []string{
			"../../../../../templates/artifacts/*.json",
			"../../../../../templates/compiler-*/artifacts/*.json",
		} {
			found, err := filepath.Glob(defaults)
			require.NoError(t, err)
			require.NotEmpty(t, found, defaults)
			paths = append(paths, found...)
		}
		for _, path := range paths {
			t.Run(strings.TrimLeft(path, "./"), func(t *testing.T) {
				doc, err := os.ReadFile(path)
				require.NoError(t, err)
				var compiled struct{ CodeHash string }
				require.NoError(t, json.Unmarshal(doc, &compiled))
				require.Equal(t, compiled.CodeHash, codeHashOf(t, string(doc)))
			})
		}
	})

	t.Run("compiler documentation vector", func(t *testing.T) {
		d := Definition{
			ContractName:      "SingleSig",
			ConstructorInputs: []Field{{"user", "pubkey"}},
			Functions: []Function{{
				Name: "spend",
				Arkade: &Covenant{
					Inputs: []Field{{"userSig", "signature"}},
					Asm:    []string{"<user>", "OP_CHECKSIG"},
				},
				Leaves: []Leaf{{
					Name: "spend", Asm: []string{"<OPERATOR_KEY:spend>", "OP_CHECKSIG"},
					Witness: []WitnessItem{{
						Name: "userSig", Type: "signature", Encoding: "schnorr-64", Injected: true,
					}},
				}},
			}},
		}
		got, err := CodeHash(d, nil)
		require.NoError(t, err)
		require.Equal(
			t, "sha256:b7c92bb98913e4a6fb8a57a76cfca211bd23581b383fa0b175b22bd8d4b9b485", got,
		)
	})

	t.Run("names", func(t *testing.T) {
		base := codeHashOf(t, hashedDoc)
		fixtures := []struct {
			name  string
			edits []string
			same  bool
		}{
			{
				name: "every identifier renamed",
				edits: []string{
					`"C"`, `"D"`, "owner", "holder", "Limits", "Bounds", `"max"`, `"top"`,
					".max", ".top", "spend", "pay", "coop", "together", "amount", "value",
					"delay", "wait", `"name":"leave"`, `"name":"exit"`, `"sig"`, `"cosig"`,
				},
				same: true,
			},
			{
				name:  "former key name",
				edits: []string{"<OPERATOR_KEY>", "<SERVER_KEY>"},
				same:  true,
			},
			{
				name:  "format version",
				edits: []string{`{"contractName"`, `{"formatVersion":2,"contractName"`},
				same:  true,
			},
			{
				name:  "unused struct",
				edits: []string{`"structs":[`, `"structs":[{"name":"Spare","fields":[]},`},
				same:  true,
			},
			{
				name:  "unused pin",
				edits: []string{`{"contractName"`, `{"contracts":{"Gone":"bad"},"contractName"`},
				same:  true,
			},
			{
				name:  "claimed code hash",
				edits: []string{`{"contractName"`, `{"codeHash":"sha256:00","contractName"`},
				same:  true,
			},
			{
				name: "constructor inputs reordered",
				edits: []string{
					`{"name":"owner","type":"pubkey"}`, `{"name":"delay","type":"int"}`,
					`{"name":"delay","type":"int"}`, `{"name":"owner","type":"pubkey"}`,
				},
			},
			{name: "emulator key", edits: []string{"<OPERATOR_KEY:spend>", "<EMULATOR_KEY:spend>"}},
			{name: "script", edits: []string{"OP_LESSTHANOREQUAL", "OP_LESSTHAN"}},
			{name: "injected", edits: []string{`,"injected":true`, ""}},
		}
		for _, f := range fixtures {
			t.Run(f.name, func(t *testing.T) {
				got := codeHashOf(t, strings.NewReplacer(f.edits...).Replace(hashedDoc))
				if f.same {
					require.Equal(t, base, got)
				} else {
					require.NotEqual(t, base, got)
				}
			})
		}
	})

	t.Run("rejects", func(t *testing.T) {
		child := []string{
			`"<limits.max>","OP_LESSTHANOREQUAL"`, `"<CONTRACT:Pay(<owner>)>","OP_DROP"`,
		}
		pin := `{"contracts":{"Pay":"sha256:` + strings.Repeat("ab", 32) + `"},"contractName"`
		fixtures := []struct {
			name  string
			edits []string
		}{
			{name: "constructor input named like a key", edits: []string{"owner", "SERVER_KEY"}},
			{name: "name that is not an identifier", edits: []string{"owner", "own-er"}},
			{name: "struct named like a builtin", edits: []string{"Limits", "Outpoint"}},
			{name: "child contract without pin", edits: child},
			{
				name: "malformed pin",
				edits: append(
					[]string{`{"contractName"`, `{"contracts":{"Pay":"sha256:00"},"contractName"`},
					child...,
				),
			},
			{
				name: "unknown child argument",
				edits: []string{
					`{"contractName"`, pin,
					`"<limits.max>","OP_LESSTHANOREQUAL"`, `"<CONTRACT:Pay(<nobody>)>","OP_DROP"`,
				},
			},
		}
		for _, f := range fixtures {
			t.Run(f.name, func(t *testing.T) {
				a, err := Parse([]byte(strings.NewReplacer(f.edits...).Replace(hashedDoc)))
				require.NoError(t, err)
				_, err = CodeHash(a.Definition, a.Contracts)
				require.ErrorIs(t, err, failure.ErrInvalidArtifact)
			})
		}
	})
}

func codeHashOf(t *testing.T, doc string) string {
	t.Helper()
	a, err := Parse([]byte(doc))
	require.NoError(t, err)
	h, err := CodeHash(a.Definition, a.Contracts)
	require.NoError(t, err)
	return h
}
