package arkd

import (
	"testing"
	"time"

	clientlib "github.com/arkade-os/arkd/pkg/client-lib"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func TestVtxos(t *testing.T) {
	fixtures := []struct {
		name  string
		since time.Time
		after int64
	}{
		{name: "every vtxo"},
		{
			name:  "those updated since, in milliseconds",
			since: time.UnixMilli(1_700_000_000_123), after: 1_700_000_000_123,
		},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			idx := &fakeIndexer{vtxos: []clientlib.Vtxo{{Script: "aa", Amount: 5}}}

			vtxos, err := NewIndexer(idx, nil).Vtxos(t.Context(), []string{"aa"}, f.since)
			require.NoError(t, err)
			require.Equal(t, []ports.Output{{Script: "aa", Amount: 5, Outpoint: ":0"}}, vtxos)
			require.Equal(t, []int64{f.after}, idx.after)
		})
	}
}

func TestGrpcTarget(t *testing.T) {
	fixtures := []struct {
		name, url, target string
	}{
		{name: "host and port", url: "http://arkd:7070", target: "arkd:7070"},
		{name: "plain host", url: "http://arkd", target: "arkd:80"},
		{name: "tls host", url: "https://arkd.example", target: "arkd.example:443"},
		{name: "no scheme", url: "localhost:7070", target: "localhost:7070"},
		{name: "ipv6 and port", url: "http://[::1]:7070", target: "[::1]:7070"},
		{name: "ipv6 host", url: "https://[::1]", target: "[::1]:443"},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			target, creds := grpcTarget(f.url)
			conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(creds))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			require.Equal(t, f.target, conn.Target())
		})
	}
}
