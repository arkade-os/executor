package schema

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/arkade-os/executor/pkg/template/artifact"
	"github.com/arkade-os/executor/pkg/template/internal/failure"
	"github.com/arkade-os/executor/pkg/template/internal/jcs"
)

func TestFixtureIDs(t *testing.T) {
	var ids map[string]string
	require.NoError(t, json.Unmarshal(fixture(t, "ids.json"), &ids))
	for name, id := range ids {
		t.Run(name, func(t *testing.T) {
			doc, err := decode(fixture(t, name))
			require.NoError(t, err)
			doc.Normalize()
			b, err := doc.Canonical()
			require.NoError(t, err)
			sum := sha256.Sum256(b)
			require.Equal(t, id, hex.EncodeToString(sum[:]), "a fixture changed: update ids.json")
		})
	}
}

func TestSpendCanonicalDropsDelegation(t *testing.T) {
	doc := fixture(t, "minimal.json")
	delegated := edited(t, doc, func(m map[string]any) {
		m["delegation"] = map[string]any{
			"schedule": map[string]any{"funds": map[string]any{"min_confirmations": 1}},
		}
	})
	d, err := decode(delegated)
	require.NoError(t, err)
	d.Normalize()
	spend, err := d.SpendCanonical()
	require.NoError(t, err)
	require.Equal(t, canonicalOf(t, doc), string(spend))
	require.NotEqual(t, canonicalOf(t, delegated), string(spend))
	require.NotNil(t, d.Delegation, "the document keeps its delegation")
}

func TestDecodeRejects(t *testing.T) {
	doc := fixture(t, "minimal.json")
	in := func(m map[string]any) map[string]any { return m["inputs"].([]any)[0].(map[string]any) }
	out := func(m map[string]any) map[string]any { return m["outputs"].([]any)[0].(map[string]any) }
	for name, edit := range map[string]func(map[string]any){
		"unknown field":         func(m map[string]any) { m["extra"] = 1 },
		"field in another case": func(m map[string]any) { m["Fees"] = m["fees"] },
		"null fees":             func(m map[string]any) { m["fees"] = nil },
		"zero exact fee": func(m map[string]any) {
			m["fees"] = map[string]any{"from": "funds", "max": 0, "exact": true}
		},
		"exact proof fee": func(m map[string]any) {
			m["type"] = "proof"
			m["fees"].(map[string]any)["exact"] = true
		},
		"false exact fee": func(m map[string]any) {
			m["fees"].(map[string]any)["exact"] = false
		},
		"null packets":      func(m map[string]any) { m["packets"] = nil },
		"null delegation":   func(m map[string]any) { m["delegation"] = nil },
		"null variables":    func(m map[string]any) { m["variables"] = nil },
		"schedule on input": func(m map[string]any) { in(m)["schedule"] = map[string]any{"immediate": true} },
		"secrets":           func(m map[string]any) { m["secrets"] = map[string]any{} },
		"top-level trigger": func(m map[string]any) { m["trigger"] = map[string]any{} },
		"old type":          func(m map[string]any) { m["type"] = "intent" },
		"immediate false":   func(m map[string]any) { m["delegation"] = schedule(map[string]any{"immediate": false}) },
		"schedule two keys": func(m map[string]any) {
			m["delegation"] = schedule(map[string]any{"immediate": true, "min_confirmations": 1})
		},
		"bad sealed name":            func(m map[string]any) { m["delegation"] = map[string]any{"sealed": []any{"X"}} },
		"format":                     func(m map[string]any) { m["format"] = "template/v2" },
		"type":                       func(m map[string]any) { m["type"] = "batch" },
		"no input":                   func(m map[string]any) { m["inputs"] = []any{} },
		"bad name":                   func(m map[string]any) { in(m)["name"] = "Funds" },
		"sequence too big":           func(m map[string]any) { in(m)["sequence"] = 4294967296 },
		"negative locktime":          func(m map[string]any) { m["locktime"] = -1 },
		"issue route without amount": func(m map[string]any) { out(m)["assets"] = []any{map[string]any{"issue": "x"}} },
		"route from input and issue": func(m map[string]any) {
			out(m)["assets"] = []any{map[string]any{"issue": "x", "from": "funds", "amount": 1}}
		},
		"control on existing asset": func(m map[string]any) {
			m["issues"] = []any{map[string]any{"name": "x", "asset": "<a>", "control": "<b>"}}
		},
		"empty value list": func(m map[string]any) { out(m)["value"] = []any{} },
		"rule on reserved type": func(m map[string]any) {
			m["packets"] = map[string]any{"output_index": 1, "rules": []any{map[string]any{"type": 5, "action": "drop", "from": "funds"}}}
		},
		"negative index":             func(m map[string]any) { out(m)["index"] = -1 },
		"asset amount without asset": func(m map[string]any) { out(m)["assets"] = []any{map[string]any{"from": "funds", "amount": 5}} },
		"unmatched typo":             func(m map[string]any) { m["packets"] = map[string]any{"output_index": 1, "unmatched": "ignore"} },
		"program in a locking":       func(m map[string]any) { out(m)["locking"] = map[string]any{"program": "x"} },
		"binding of two keys": func(m map[string]any) {
			out(m)["value"].(map[string]any)["amount"] = map[string]any{"program": "x", "y": 1}
		},
		"empty pool":                func(m map[string]any) { out(m)["value"].(map[string]any)["from"] = []any{} },
		"taptree not a placeholder": func(m map[string]any) { in(m)["contract"].(map[string]any)["taptree"] = "tree" },
		"artifact ref extra key": func(m map[string]any) {
			in(m)["contract"].(map[string]any)["definition"] = map[string]any{"artifact": "00", "x": 1}
		},
		"empty input type":  func(m map[string]any) { in(m)["type"] = "" },
		"empty output type": func(m map[string]any) { out(m)["type"] = "" },
		"empty taptree":     func(m map[string]any) { in(m)["contract"].(map[string]any)["taptree"] = "" },
		"empty asset id":    func(m map[string]any) { out(m)["assets"] = []any{map[string]any{"from": "funds", "asset": ""}} },
		"empty unmatched":   func(m map[string]any) { m["packets"] = map[string]any{"output_index": 1, "unmatched": ""} },
		"null amount":       func(m map[string]any) { out(m)["value"].(map[string]any)["amount"] = nil },
		"array amount":      func(m map[string]any) { out(m)["value"].(map[string]any)["amount"] = []any{} },
		"object amount":     func(m map[string]any) { out(m)["value"].(map[string]any)["amount"] = map[string]any{"x": 1} },
		"too many outputs": func(m map[string]any) {
			m["outputs"] = slices.Repeat(m["outputs"].([]any), math.MaxUint16+1)
		},
		"lead overflowing a duration": func(m map[string]any) {
			m["delegation"] = schedule(map[string]any{"before_expiry_seconds": math.MaxUint32 + 1})
		},
		"trigger lifetime overflowing a duration": func(m map[string]any) {
			m["delegation"] = map[string]any{"trigger": map[string]any{"funds": map[string]any{
				"packet": 2, "decode": "raw", "require": map[string]any{"raw": "0x00"},
				"capture":               map[string]any{"x": "raw"},
				"expires_after_seconds": math.MaxUint32 + 1,
			}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decode(edited(t, doc, edit))
			require.ErrorIs(t, err, failure.ErrInvalidTemplate)
		})
	}
}

func TestPooledOutputValueIsRefused(t *testing.T) {
	for name, from := range map[string]any{"several inputs": []any{"funds", "extra"}, "one in a list": []any{"funds"}, "empty": []any{}} {
		doc := edited(t, fixture(t, "minimal.json"), func(m map[string]any) {
			m["outputs"].([]any)[0].(map[string]any)["value"] = map[string]any{"from": from}
		})
		_, err := decode(doc)
		require.ErrorIs(t, err, failure.ErrInvalidTemplate, name)
	}
}

func TestInlineDefinitionErrorIsArtifactOnly(t *testing.T) {
	doc := edited(t, fixture(t, "minimal.json"), func(m map[string]any) {
		m["inputs"].([]any)[0].(map[string]any)["contract"].(map[string]any)["definition"].(map[string]any)["functions"] = []any{}
	})
	_, err := decode(doc)
	require.ErrorIs(t, err, artifact.ErrInvalid)
	require.NotErrorIs(t, err, failure.ErrInvalidTemplate)
}

func TestCanonicalKeepsForms(t *testing.T) {
	doc := fixture(t, "minimal.json")
	c := canonicalOf(t, edited(t, doc, func(m map[string]any) {
		m["fees"] = map[string]any{"from": "funds", "max": "<x>"}
		m["delegation"] = schedule(map[string]any{"before_expiry_seconds": 10})
		m["packets"] = map[string]any{"output_index": 1, "unmatched": "drop"}
	}))
	require.Contains(t, c, `"max":"<x>"`)
	require.Contains(t, c, `"before_expiry_seconds":10`)
	require.NotContains(t, c, "unmatched")

	c = canonicalOf(t, edited(t, doc, func(m map[string]any) {
		m["packets"] = map[string]any{"output_index": 1, "unmatched": "reject"}
	}))
	require.Contains(t, c, `"unmatched":"reject"`)

	claim := fixture(t, "claim.json")
	rule := func(m map[string]any) map[string]any {
		return m["delegation"].(map[string]any)["trigger"].(map[string]any)["htlc"].(map[string]any)
	}
	zero := edited(t, claim, func(m map[string]any) { rule(m)["min_value"] = 0 })
	none := edited(t, claim, func(m map[string]any) { delete(rule(m), "min_value") })
	immediate := edited(t, claim, func(m map[string]any) {
		m["delegation"].(map[string]any)["schedule"] = map[string]any{
			"htlc": map[string]any{"immediate": true},
		}
	})
	require.Equal(
		t, canonicalOf(t, claim), canonicalOf(t, immediate), "an immediate schedule is the default",
	)
	require.Equal(t, canonicalOf(t, none), canonicalOf(t, zero))
	require.NotEqual(t, canonicalOf(t, claim), canonicalOf(t, zero))
}

func canonicalOf(t *testing.T, doc []byte) string {
	t.Helper()
	d, err := decode(doc)
	require.NoError(t, err)
	d.Normalize()
	b, err := d.Canonical()
	require.NoError(t, err)
	return string(b)
}

func decode(doc []byte) (*Template, error) {
	v, err := jcs.Decode(doc)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", failure.ErrInvalidTemplate, err)
	}
	return DecodeValue(v)
}

func fixture(t testing.TB, name string) []byte {
	t.Helper()
	defaults := filepath.Join("..", "..", "..", "..", "..", "..", "templates")
	for _, dir := range []string{
		filepath.Join("..", "..", "..", "..", "testdata"), filepath.Join(defaults, "emulator"),
		defaults,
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

// schedule is a delegation scheduling input funds by s.
func schedule(s map[string]any) map[string]any {
	return map[string]any{"schedule": map[string]any{"funds": s}}
}
