package grpc

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAllow(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for _, tc := range []struct {
		name   string
		others int
	}{
		{name: "a client alone"},
		{name: "a client whose arrival purges the idle ones", others: 1023},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newRateLimiter(1)
			for i := range tc.others {
				require.True(t, l.allow(strconv.Itoa(i), now))
			}
			for range l.burst {
				require.True(t, l.allow("new", now))
			}
			require.False(t, l.allow("new", now))
		})
	}
}

func TestRateLimiterRefusesAClientOverItsRate(t *testing.T) {
	limited := newRateLimiter(
		1,
	).middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	for range 10 {
		require.Equal(t, http.StatusOK, serve(limited, "203.0.113.7:4000"))
	}
	require.Equal(
		t, http.StatusTooManyRequests, serve(limited, "203.0.113.7:4001"),
		"the port does not count",
	)
	require.Equal(
		t, http.StatusOK, serve(limited, "203.0.113.8:4000"), "another client has its own bucket",
	)
}

func TestRateLimiterExemptsLoopback(t *testing.T) {
	limited := newRateLimiter(
		1,
	).middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for range 50 {
		require.Equal(t, http.StatusOK, serve(limited, "127.0.0.1:4000"))
		require.Equal(t, http.StatusOK, serve(limited, "[::1]:4000"))
	}
}

func serve(h http.Handler, remote string) int {
	req := httptest.NewRequest(http.MethodGet, "/v1/info", nil)
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}
