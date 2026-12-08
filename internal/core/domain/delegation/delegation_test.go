package delegation

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/arkade-os/emulator/pkg/arkade"
	"github.com/arkade-os/executor/pkg/template"
	"github.com/arkade-os/executor/pkg/template/artifact"
	"github.com/arkade-os/executor/templates"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/stretchr/testify/require"
)

func TestOnlyActiveDelegationCanBeCancelled(t *testing.T) {
	d := Delegation{Status: StatusActive}
	require.NoError(t, d.Cancel())
	require.Equal(t, StatusCancelled, d.Status)
	for _, status := range []string{StatusCancelled, StatusExpired} {
		d := Delegation{Status: status}
		require.ErrorIs(t, d.Cancel(), ErrNotActive, status)
		require.Equal(t, status, d.Status)
	}
}

func TestOnlyCancelledDelegationCanBeResumed(t *testing.T) {
	d := Delegation{Status: StatusCancelled}
	require.NoError(t, d.Resume())
	require.Equal(t, StatusActive, d.Status)
	for _, status := range []string{StatusActive, StatusExpired} {
		d := Delegation{Status: status}
		require.ErrorIs(t, d.Resume(), ErrNotCancelled, status)
		require.Equal(t, status, d.Status)
	}
}

func TestNewDelegationDerivesVtxoAddressAndInputFromTemplate(t *testing.T) {
	p := renewalParams(t)
	d, err := NewDelegation(p)
	require.NoError(t, err)
	require.Equal(t, StatusActive, d.Status)
	require.Zero(t, d.StreamID)
	require.Equal(t, p.Template.ID(), d.TemplateID)
	require.Equal(t, fingerprint(p.Template.ID(), p.Variables), d.Fingerprint)
	require.Equal(t, p.Variables, d.Variables)
	require.Nil(t, d.ExpiresAt)
	require.True(t, strings.HasPrefix(d.Inputs[0].Address, arklib.BitcoinRegTest.Addr))

	require.Len(t, d.Inputs, 1)
	in := d.Inputs[0]
	require.Equal(t, "funds", in.Name)
	require.False(t, in.Onchain)
	require.NotEmpty(t, in.Tapscripts)
	require.Len(t, in.Script, 68)
	require.True(t, strings.HasPrefix(in.Script, "5120"))

	decoded, err := arklib.DecodeAddressV0(d.Inputs[0].Address)
	require.NoError(t, err)
	require.Equal(
		t, in.Script, "5120"+hex.EncodeToString(schnorr.SerializePubKey(decoded.VtxoTapKey)),
	)
	require.Equal(
		t, schnorr.SerializePubKey(p.Signers.Operator), schnorr.SerializePubKey(decoded.Signer),
	)
}

func TestNewDelegationKeepsExpiryAndVariablesChangeTheAddress(t *testing.T) {
	p := renewalParams(t)
	expires := p.Now.Add(48 * time.Hour)
	p.ExpiresAt = &expires
	d, err := NewDelegation(p)
	require.NoError(t, err)
	require.Equal(t, &expires, d.ExpiresAt)

	other := renewalParams(t)
	other.Variables["max_fee"] = scriptNum(2000)
	o, err := NewDelegation(other)
	require.NoError(t, err)
	require.NotEqual(t, d.Inputs[0].Address, o.Inputs[0].Address)
	require.NotEqual(t, d.Fingerprint, o.Fingerprint)
}

func TestNewDelegationRegistersEveryInput(t *testing.T) {
	p := renewalParams(t)
	p.Template = parseDoc(t, signedByArkd(t, "counter.json"))
	p.Variables = nil
	d, err := NewDelegation(p)
	require.NoError(t, err)
	require.Len(t, d.Inputs, 2)
	require.NotEqual(t, d.Inputs[0].Script, d.Inputs[1].Script)
	require.NotEmpty(t, d.Inputs[0].Address)
	require.NotEmpty(t, d.Inputs[1].Address)
	require.NotEqual(t, d.Inputs[0].Address, d.Inputs[1].Address)
	require.Equal(t, uint32(0xffffffff), d.Inputs[0].Sequence)
	require.Equal(t, uint32(0xffffffff), d.Inputs[1].Sequence)
	require.Zero(t, d.Inputs[0].TxLocktime)
}

func TestNewDelegationRefusesTwoSlotsOnTheSameScript(t *testing.T) {
	p := renewalParams(t)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(signedByArkd(t, "counter.json"), &doc))
	inputs := doc["inputs"].([]any)
	raw, err := json.Marshal(inputs[0])
	require.NoError(t, err)
	var copy map[string]any
	require.NoError(t, json.Unmarshal(raw, &copy))
	copy["name"] = inputs[1].(map[string]any)["name"]
	inputs[1] = copy
	encoded, err := json.Marshal(doc)
	require.NoError(t, err)
	p.Template = parseDoc(t, encoded)
	p.Variables = nil
	_, err = NewDelegation(p)
	require.ErrorIs(t, err, ErrInvalidArgs)
	require.ErrorContains(t, err, "same script")
}

func TestNewDelegationRefusesStreamTriggerTemplates(t *testing.T) {
	p := renewalParams(t)
	p.Template = parseDoc(t, fixture(t, "claim.json"))
	_, err := NewDelegation(p)
	require.ErrorIs(t, err, ErrStreamOnly)
}

func TestNewDelegationRefusesMalformedOrMismatchedVariables(t *testing.T) {
	for name, mutate := range map[string]func(map[string]string){
		"upper-case hex": func(v map[string]string) { v["owner"] = strings.ToUpper(v["owner"]) },
		"odd hex":        func(v map[string]string) { v["owner"] = "abc" },
		"missing":        func(v map[string]string) { delete(v, "owner") },
		"extra":          func(v map[string]string) { v["other"] = "00" },
		"wrong type":     func(v map[string]string) { v["owner"] = "00" },
	} {
		t.Run(name, func(t *testing.T) {
			p := renewalParams(t)
			mutate(p.Variables)
			_, err := NewDelegation(p)
			require.ErrorIs(t, err, ErrInvalidArgs)
		})
	}
}

func TestNewDelegationCapsTheSizeOfVariables(t *testing.T) {
	size := 0
	for _, value := range renewalParams(t).Variables {
		size += len(value) / 2
	}
	tests := []struct {
		name string
		max  int
		err  error
	}{
		{name: "no cap"},
		{name: "at the cap", max: size},
		{name: "over the cap", max: size - 1, err: ErrInvalidArgs},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := renewalParams(t)
			p.MaxVariablesBytes = tt.max
			_, err := NewDelegation(p)
			require.ErrorIs(t, err, tt.err)
		})
	}
}

func TestNewDelegationWithSecretsNeedsAnSealingKey(t *testing.T) {
	_, err := NewDelegation(secretParams(t, nil))
	require.ErrorIs(t, err, ErrNoSealingKey)

	d, err := NewDelegation(
		secretParams(t, func([]byte) ([]byte, error) { return make([]byte, 32), nil }),
	)
	require.NoError(t, err)
	require.NotEmpty(t, d.Inputs[0].Address)
}

func TestNewDelegationRefusesOperatorKeyOnAnOnchainLeaf(t *testing.T) {
	p := renewalParams(t)
	raw := bytes.ReplaceAll(
		fixture(t, "minimal.json"), []byte("BATCH_COSIGNER_KEY"), []byte("OPERATOR_KEY"),
	)
	p.Template = parseDoc(t, raw)
	p.Variables = nil
	_, err := NewDelegation(p)
	require.ErrorIs(t, err, ErrInvalidArgs)
	require.NotErrorIs(t, err, ErrBatchCosignerKeyLeaf)
}

func TestNewDelegationRefusesLeafSignedByTheBatchCosignerKey(t *testing.T) {
	p := renewalParams(t)
	p.Template = parseDoc(t, fixture(t, "minimal.json"))
	p.Variables = nil
	_, err := NewDelegation(p)
	require.ErrorIs(t, err, ErrBatchCosignerKeyLeaf)
}

func TestNewDelegationAcceptsBatchCosignerKeyUsedOnlyInsideACovenant(t *testing.T) {
	p := renewalParams(t)
	p.Template = parseDoc(t, templates.Templates["board.json"])
	p.Variables["boarding_exit_delay"] = scriptNum(1<<22 | 2)
	_, err := NewDelegation(p)
	require.NoError(t, err)
}

func TestNewDelegationInputKeepsTheRefundLeafLocktimeButNotTheClaimLeaf(t *testing.T) {
	p := spawnParams(t)
	var v struct{ Vars map[string]string }
	require.NoError(t, json.Unmarshal(fixture(t, "vhtlc_vector.json"), &v))
	p2 := DelegationParams{
		Variables: v.Vars, Now: p.Now, Signers: p.Signers, Decrypt: p.Decrypt,
		Network: arklib.BitcoinRegTest,
	}
	p2.Template = parseDoc(t, signedByArkd(t, "vhtlc_refund.json"))
	d, err := NewDelegation(p2)
	require.NoError(t, err)
	require.Equal(t, arklib.AbsoluteLocktime(1791000000), d.Inputs[0].Locktime)

	p2.Template = parseDoc(t, signedByArkd(t, "vhtlc_claim.json"))
	d, err = NewDelegation(p2)
	require.NoError(t, err)
	require.Zero(t, d.Inputs[0].Locktime)
}

func TestNewDelegationExpiryMustBeInTheFutureAndBeyondMinTTL(t *testing.T) {
	for name, tc := range map[string]struct {
		min   time.Duration
		ahead time.Duration
		ok    bool
	}{
		"past":          {min: 0, ahead: -time.Second},
		"now":           {min: 0, ahead: 0},
		"future no min": {min: 0, ahead: time.Second, ok: true},
		"under min":     {min: time.Hour, ahead: time.Hour - time.Second},
		"at min":        {min: time.Hour, ahead: time.Hour, ok: true},
		"over min":      {min: time.Hour, ahead: 2 * time.Hour, ok: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := renewalParams(t)
			p.MinExpiry = tc.min
			at := p.Now.Add(tc.ahead)
			p.ExpiresAt = &at
			_, err := NewDelegation(p)
			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrInvalidArgs)
		})
	}
}

func TestEveryArkNetworkMapsToChainParamsAndUnknownFails(t *testing.T) {
	for _, n := range []arklib.Network{
		arklib.Bitcoin, arklib.BitcoinTestNet, arklib.BitcoinTestNet4, arklib.BitcoinSigNet, arklib.BitcoinMutinyNet, arklib.BitcoinRegTest,
	} {
		_, err := chainParams(n)
		require.NoError(t, err, n.Name)
	}
	_, err := chainParams(arklib.Network{Name: "moon"})
	require.Error(t, err)
}

func TestNewDelegationResolvesTheSignerKeysOfItsAddresses(t *testing.T) {
	p := renewalParams(t)
	operator, rotated, retired := p.Signers.Operator, scalarKey(5), scalarKey(6)
	batchCosigner := p.Signers.BatchCosigner
	plain, err := NewDelegation(p)
	require.NoError(t, err)
	emulatedDoc := templates.EmulatorTemplates["renew.json"]
	emulated := builtOn(t, p, emulatedDoc, template.Keys{
		Operator: operator, Emulator: retired, BatchCosigner: batchCosigner,
	})
	past, ahead := p.Now.Add(-time.Second), p.Now.Add(time.Hour)
	fixtures := []struct {
		name      string
		template  []byte
		signers   Signers
		addresses []string
		want      error
		inputs    []Input
	}{
		{
			name:      "of the current signer key",
			signers:   Signers{Operator: operator},
			addresses: plain.Addresses(),
			inputs:    plain.Inputs,
		},
		{
			name:      "of an operator key arkd rotated away from",
			signers:   Signers{Operator: rotated, Deprecated: []Signer{{Pubkey: operator}}},
			addresses: plain.Addresses(),
			inputs:    plain.Inputs,
		},
		{
			name:      "of the emulator key arkd's signer took over",
			template:  emulatedDoc,
			signers:   Signers{Operator: operator, Deprecated: []Signer{{Pubkey: retired}}},
			addresses: emulated.Addresses(),
			inputs:    emulated.Inputs,
		},
		{
			name:     "of a rotated operator key next to the emulator key",
			template: emulatedDoc,
			signers: Signers{
				Operator: rotated, Deprecated: []Signer{{Pubkey: operator}, {Pubkey: retired}},
			},
			addresses: emulated.Addresses(),
			inputs:    emulated.Inputs,
		},
		{
			name:     "none, for a contract naming the emulator key",
			template: emulatedDoc,
			signers:  Signers{Operator: operator, Deprecated: []Signer{{Pubkey: retired}}},
			want:     ErrInvalidArgs,
		},
		{
			name: "of a deprecated key before its cutoff",
			signers: Signers{
				Operator: rotated, Deprecated: []Signer{{Pubkey: operator, Cutoff: ahead}},
			},
			addresses: plain.Addresses(),
			inputs:    plain.Inputs,
		},
		{
			name:      "in upper case",
			signers:   Signers{Operator: operator},
			addresses: []string{strings.ToUpper(plain.Inputs[0].Address)},
			inputs:    plain.Inputs,
		},
		{
			name: "of a deprecated key past its cutoff",
			signers: Signers{
				Operator: rotated, Deprecated: []Signer{{Pubkey: operator, Cutoff: past}},
			},
			addresses: plain.Addresses(),
			want:      ErrSignerDeprecated,
		},
		{
			name:     "of the emulator key past its cutoff",
			template: emulatedDoc,
			signers: Signers{
				Operator: operator, Deprecated: []Signer{{Pubkey: retired, Cutoff: past}},
			},
			addresses: emulated.Addresses(),
			want:      ErrSignerDeprecated,
		},
		{
			name: "none, for a contract that does not name the key past its cutoff",
			signers: Signers{
				Operator: operator, Deprecated: []Signer{{Pubkey: retired, Cutoff: past}},
			},
			inputs: plain.Inputs,
		},
		{
			name:      "of a key arkd does not hold",
			signers:   Signers{Operator: rotated},
			addresses: plain.Addresses(),
			want:      ErrInvalidArgs,
		},
		{
			name:      "one too many",
			signers:   Signers{Operator: operator},
			addresses: append(plain.Addresses(), plain.Inputs[0].Address),
			want:      ErrInvalidArgs,
		},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			p := p
			p.Signers, p.Addresses = f.signers, f.addresses
			p.Signers.BatchCosigner = batchCosigner
			if f.template != nil {
				p.Template = parseDoc(t, f.template)
			}
			d, err := NewDelegation(p)
			if f.want != nil {
				require.ErrorIs(t, err, f.want)
				return
			}
			require.NoError(t, err)
			require.Equal(t, f.inputs, d.Inputs)
		})
	}

	t.Run("none asks for arkd's current signer key", func(t *testing.T) {
		p := p
		p.Signers = Signers{
			Operator: rotated, BatchCosigner: batchCosigner,
			Deprecated: []Signer{{Pubkey: operator}},
		}
		current, err := NewDelegation(p)
		require.NoError(t, err)
		require.Equal(t, plain.Fingerprint, current.Fingerprint)
		require.NotEqual(t, plain.Scripts(), current.Scripts())
		decoded, err := arklib.DecodeAddressV0(current.Inputs[0].Address)
		require.NoError(t, err)
		require.True(t, decoded.Signer.IsEqual(rotated))
	})
}

func TestInstantiate(t *testing.T) {
	p := renewalParams(t)
	operator, rotated, retired := p.Signers.Operator, scalarKey(5), scalarKey(6)
	tmpl := parseDoc(t, templates.EmulatorTemplates["renew.json"])
	registered := builtOn(t, p, templates.EmulatorTemplates["renew.json"], template.Keys{
		Operator: operator, Emulator: retired, BatchCosigner: p.Signers.BatchCosigner,
	})
	past := time.Unix(1, 0)
	fixtures := []struct {
		name      string
		signers   Signers
		variables map[string]string
		want      error
	}{
		{
			name:    "the emulator key arkd's signer took over",
			signers: Signers{Operator: operator, Deprecated: []Signer{{Pubkey: retired}}},
		},
		{
			name: "an operator key arkd rotated away from",
			signers: Signers{
				Operator: rotated, Deprecated: []Signer{{Pubkey: operator}, {Pubkey: retired}},
			},
		},
		{
			name: "deprecated keys past their cutoff",
			signers: Signers{
				Operator: rotated,
				Deprecated: []Signer{
					{Pubkey: operator, Cutoff: past}, {Pubkey: retired, Cutoff: past},
				},
			},
		},
		{
			name:    "an operator key arkd no longer holds",
			signers: Signers{Operator: rotated, Deprecated: []Signer{{Pubkey: retired}}},
			want:    ErrNoSigner,
		},
		{
			name:    "an emulator key arkd does not hold",
			signers: Signers{Operator: operator},
			want:    ErrInvalidArgs,
		},
		{
			name:      "malformed variables",
			signers:   Signers{Operator: operator, Deprecated: []Signer{{Pubkey: retired}}},
			variables: map[string]string{"owner": "nope"},
			want:      ErrInvalidArgs,
		},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			d := *registered
			if f.variables != nil {
				d.Variables = f.variables
			}
			f.signers.BatchCosigner = p.Signers.BatchCosigner
			inst, keys, err := d.Instantiate(tmpl, f.signers, nil)
			if f.want != nil {
				require.ErrorIs(t, err, f.want)
				return
			}
			require.NoError(t, err)
			require.Equal(t, d.Inputs[0].Script, hex.EncodeToString(inst.PkScript(0)))
			require.True(t, keys.Operator.IsEqual(operator))
			require.True(t, keys.Emulator.IsEqual(retired))
		})
	}
}

func renewalParams(t *testing.T) DelegationParams {
	t.Helper()
	tmpl := parseDoc(t, templates.Templates["renew.json"])
	owner, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	return DelegationParams{
		Template: tmpl,
		Variables: map[string]string{
			"owner": hex.EncodeToString(
				owner.PubKey().SerializeCompressed(),
			),
			"exit_delay":     scriptNum(1<<22 | 1),
			"renewal_window": scriptNum(1024),
			"max_fee":        scriptNum(1000),
		},
		Now: time.Unix(1_800_000_000, 0), MinExpiry: 24 * time.Hour,
		Signers: testSigners(t), Network: arklib.BitcoinRegTest,
	}
}

func secretParams(t *testing.T, decrypt func([]byte) ([]byte, error)) DelegationParams {
	t.Helper()
	p := renewalParams(t)
	p.Template = parseDoc(t, []byte(`{
  "format": "template/v1",
  "type": "virtual",
  "variables": {"preimage": "bytes32"},
  "inputs": [
    {
      "name": "htlc",
      "contract": {
        "definition": {
          "contractName": "HashLock",
          "constructorInputs": [{"name": "h", "type": "bytes20"}],
          "structs": [],
          "functions": [
            {
              "name": "claim",
              "leaves": [
                {
                  "name": "claim",
                  "asm": ["OP_HASH160", "<h>", "OP_EQUALVERIFY", "<OPERATOR_KEY>", "OP_CHECKSIG"],
                  "witness": [
                    {"name": "preimage", "type": "bytes32", "encoding": "raw"},
                    {"name": "operatorSig", "type": "signature", "encoding": "schnorr-64", "injected": true}
                  ]
                }
              ]
            }
          ]
        },
        "arguments": {"h": "$(<preimage> OP_HASH160)"}
      },
      "spend": {"function": "claim", "leaf": "claim", "witness": {"preimage": "<preimage>"}}
    }
  ],
  "outputs": [
    {
      "name": "payout",
      "index": 0,
      "value": {"from": "htlc"},
      "locking": "5120f9308a019258c31049344f85f89d5229b531c845836f99b08601f113bce036f9"
    }
  ],
  "delegation": {"sealed": ["preimage"]}
}`))
	p.Variables = map[string]string{"preimage": "00"}
	p.Decrypt = decrypt
	return p
}

func parseDoc(t *testing.T, doc []byte) *template.Template {
	t.Helper()
	tmpl, err := template.Parse(doc, artifactDocs())
	require.NoError(t, err)
	return tmpl
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	doc, err := os.ReadFile("../../../../pkg/template/testdata/" + name)
	require.NoError(t, err)
	return doc
}

func signedByArkd(t *testing.T, name string) []byte {
	t.Helper()
	return bytes.ReplaceAll(
		fixture(t, name), []byte("<EMULATOR_KEY:"), []byte("<OPERATOR_KEY:"),
	)
}

func builtOn(t *testing.T, p DelegationParams, doc []byte, keys template.Keys) *Delegation {
	t.Helper()
	p.Template = parseDoc(t, doc)
	d, err := p.build(0, keys)
	require.NoError(t, err)
	return d
}

func testSigners(t *testing.T) Signers {
	t.Helper()
	keys := make([]*btcec.PublicKey, 2)
	for i := range keys {
		k, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		keys[i] = k.PubKey()
	}
	return Signers{Operator: keys[0], BatchCosigner: keys[1]}
}

func scriptNum(n int64) string {
	b, _ := arkade.BigNumFromInt64(n).Bytes()
	return hex.EncodeToString(b)
}

func artifactDocs() map[string][]byte {
	docs := map[string][]byte{}
	for _, set := range []map[string][]byte{templates.EmulatorArtifacts, templates.Artifacts} {
		for _, a := range set {
			if parsed, err := artifact.Parse(a); err == nil {
				docs[parsed.ID()] = a
			}
		}
	}
	return docs
}
