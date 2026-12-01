package arkd

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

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
