package arkd

import (
	"encoding/hex"
	"testing"
	"time"

	clientlib "github.com/arkade-os/arkd/pkg/client-lib"
	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/stretchr/testify/require"
)

func TestDeprecatedSigners(t *testing.T) {
	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pubkey := hex.EncodeToString(key.PubKey().SerializeCompressed())
	fixtures := []struct {
		name    string
		keys    []clientlib.DeprecatedSignerInfo
		want    []delegation.Signer
		wantErr string
	}{
		{name: "none", want: []delegation.Signer{}},
		{
			name: "a key arkd never refuses",
			keys: []clientlib.DeprecatedSignerInfo{{PubKey: pubkey}},
			want: []delegation.Signer{{Pubkey: key.PubKey()}},
		},
		{
			name: "a cutoff in unix seconds",
			keys: []clientlib.DeprecatedSignerInfo{{PubKey: pubkey, CutoffDate: 1_800_000_000}},
			want: []delegation.Signer{
				{Pubkey: key.PubKey(), Cutoff: time.Unix(1_800_000_000, 0)},
			},
		},
		{
			name:    "not a key",
			keys:    []clientlib.DeprecatedSignerInfo{{PubKey: "02ab"}},
			wantErr: `arkd deprecated signer key "02ab"`,
		},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			got, err := deprecatedSigners(f.keys)
			if f.wantErr != "" {
				require.ErrorContains(t, err, f.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, f.want, got)
		})
	}
}
