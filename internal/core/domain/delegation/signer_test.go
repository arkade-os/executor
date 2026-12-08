package delegation

import (
	"testing"
	"time"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/arkade-os/executor/pkg/template"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/stretchr/testify/require"
)

func TestCurrent(t *testing.T) {
	signers := Signers{
		Operator: scalarKey(1), Deprecated: []Signer{{Pubkey: scalarKey(6)}},
		BatchCosigner: scalarKey(99),
		ExitDelay:     arklib.RelativeLocktime{Type: arklib.LocktimeTypeBlock, Value: 144},
	}
	require.Equal(t, template.Keys{
		Operator: signers.Operator, BatchCosigner: signers.BatchCosigner,
		ExitDelay: signers.ExitDelay,
	}, signers.Current(), "never a deprecated key, nor an emulator's")
}

func TestCandidates(t *testing.T) {
	operator, rotated, retired := scalarKey(1), scalarKey(5), scalarKey(6)
	fixtures := []struct {
		name     string
		signers  Signers
		emulated bool
		want     [][2]*btcec.PublicKey
	}{
		{
			name:    "the current signer key alone",
			signers: Signers{Operator: operator},
			want:    [][2]*btcec.PublicKey{{operator, nil}},
		},
		{
			name:     "no emulator key to name",
			signers:  Signers{Operator: operator},
			emulated: true,
			want:     [][2]*btcec.PublicKey{{operator, nil}},
		},
		{
			name:    "a deprecated key stands for the operator",
			signers: Signers{Operator: operator, Deprecated: []Signer{{Pubkey: rotated}}},
			want:    [][2]*btcec.PublicKey{{operator, nil}, {rotated, nil}},
		},
		{
			name:     "a deprecated key stands for the operator or the emulator",
			signers:  Signers{Operator: operator, Deprecated: []Signer{{Pubkey: retired}}},
			emulated: true,
			want:     [][2]*btcec.PublicKey{{operator, retired}, {retired, retired}},
		},
		{
			name: "every pair of deprecated keys",
			signers: Signers{
				Operator: operator, Deprecated: []Signer{{Pubkey: rotated}, {Pubkey: retired}},
			},
			emulated: true,
			want: [][2]*btcec.PublicKey{
				{operator, rotated}, {operator, retired}, {rotated, rotated}, {rotated, retired},
				{retired, rotated}, {retired, retired},
			},
		},
		{
			name: "a key listed twice counts once",
			signers: Signers{
				Operator: operator, Deprecated: []Signer{{Pubkey: retired}, {Pubkey: retired}},
			},
			emulated: true,
			want:     [][2]*btcec.PublicKey{{operator, retired}, {retired, retired}},
		},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			f.signers.BatchCosigner = scalarKey(99)
			var got [][2]*btcec.PublicKey
			for _, keys := range f.signers.Candidates(f.emulated) {
				require.Equal(t, f.signers.BatchCosigner, keys.BatchCosigner)
				got = append(got, [2]*btcec.PublicKey{keys.Operator, keys.Emulator})
			}
			require.Equal(t, f.want, got)
		})
	}
}

func TestAccepts(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	operator, rotated, retired := scalarKey(1), scalarKey(5), scalarKey(6)
	fixtures := []struct {
		name   string
		cutoff time.Time
		keys   template.Keys
		typ    template.Type
		want   bool
	}{
		{
			name:   "the current key",
			cutoff: now.Add(-time.Hour),
			keys:   template.Keys{Operator: operator},
			typ:    template.Proof,
			want:   true,
		},
		{
			name: "a deprecated operator without a cutoff",
			keys: template.Keys{Operator: rotated},
			typ:  template.Proof,
			want: true,
		},
		{
			name:   "a deprecated operator before its cutoff",
			cutoff: now.Add(time.Hour),
			keys:   template.Keys{Operator: rotated},
			typ:    template.Virtual,
			want:   true,
		},
		{
			name:   "a deprecated operator at its cutoff",
			cutoff: now,
			keys:   template.Keys{Operator: rotated},
			typ:    template.Proof,
			want:   true,
		},
		{
			name:   "a deprecated operator past its cutoff in a batch",
			cutoff: now.Add(-time.Second),
			keys:   template.Keys{Operator: rotated},
			typ:    template.Proof,
		},
		{
			name:   "a deprecated operator past its cutoff offchain",
			cutoff: now.Add(-time.Second),
			keys:   template.Keys{Operator: rotated},
			typ:    template.Virtual,
		},
		{
			name:   "a deprecated emulator past its cutoff",
			cutoff: now.Add(-time.Second),
			keys:   template.Keys{Operator: operator, Emulator: retired},
			typ:    template.Proof,
		},
		{
			name:   "a deprecated operator past its cutoff onchain",
			cutoff: now.Add(-time.Second),
			keys:   template.Keys{Operator: rotated, Emulator: retired},
			typ:    template.Onchain,
			want:   true,
		},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			signers := Signers{
				Operator: operator,
				Deprecated: []Signer{
					{Pubkey: rotated, Cutoff: f.cutoff}, {Pubkey: retired, Cutoff: f.cutoff},
				},
			}
			require.Equal(t, f.want, signers.Accepts(f.keys, f.typ, now))
		})
	}
}
