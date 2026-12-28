package electrum

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/stretchr/testify/require"
)

func TestNewClient(t *testing.T) {
	t.Run("refuses what is not an electrum url", func(t *testing.T) {
		for _, url := range []string{"", "localhost:50001", "http://localhost:50001", "tcp://"} {
			_, err := NewWatcher(url)
			require.Error(t, err, url)
		}
		_, err := NewWatcher("tcp://127.0.0.1:1")
		require.Error(t, err, "nothing listens")
	})

	t.Run("tls urls handshake", func(t *testing.T) {
		srv := newChain(t, 100)
		for _, scheme := range []string{"ssl", "tls"} {
			_, err := newWatcher(scheme+"://"+srv.addr(), timings{request: 100 * time.Millisecond})
			require.Error(t, err, "the plain stand-in does not speak TLS")
		}
	})

	t.Run("server version refused", func(t *testing.T) {
		srv := newServer(t, func(string, []any) (any, *rpcError) {
			return nil, &rpcError{Code: 1, Message: "no"}
		})
		_, err := NewWatcher(srv.url())
		require.ErrorContains(t, err, "server.version")
	})
}

func TestKeep(t *testing.T) {
	t.Run("keeps trying until the server returns", func(t *testing.T) {
		srv := newChain(t, 100)
		w := newTestWatcher(t, srv)
		sub, err := w.Subscribe(t.Context(), []string{"aa"})
		require.NoError(t, err)
		t.Cleanup(sub.Stop)
		for range 2 {
			next(t, sub)
		}

		srv.stopListening()
		srv.drop()
		_, err = w.Unspents(t.Context(), "aa")
		require.ErrorIs(t, err, ports.ErrDisconnected)
		time.Sleep(50 * time.Millisecond)
		srv.listen()
		require.Equal(t, int64(100), next(t, sub).Tip.Height)
		require.Equal(t, "aa", next(t, sub).Script)
	})
}

func TestRoundTrip(t *testing.T) {
	t.Run("replies are matched by id", func(t *testing.T) {
		srv := newServer(t, func(method string, params []any) (any, *rpcError) {
			if params[0] == scriptHashOf(t, "aa") {
				time.Sleep(100 * time.Millisecond)
			}
			return []map[string]any{
				{
					"tx_hash": strings.Repeat("ab", 32), "tx_pos": 1, "height": 0,
					"value": len(params[0].(string)),
				},
			}, nil
		})
		w := newTestWatcher(t, srv)
		var wg sync.WaitGroup
		got := make([][]ports.Output, 2)
		for i, script := range []string{"aa", "bb"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var err error
				got[i], err = w.Unspents(t.Context(), script)
				require.NoError(t, err)
			}()
		}
		wg.Wait()
		for i, script := range []string{"aa", "bb"} {
			require.Equal(
				t, []ports.Output{{
					Outpoint: strings.Repeat("ab", 32) + ":1", Script: script, Amount: 64,
				}}, got[i],
			)
		}
	})

	t.Run("request times out", func(t *testing.T) {
		srv := newChain(t, 100)
		srv.silent = "blockchain.transaction.get"
		w, err := newWatcher(
			srv.url(),
			timings{
				request: 50 * time.Millisecond, ping: time.Hour, backoff: 10 * time.Millisecond,
			},
		)
		require.NoError(t, err)
		t.Cleanup(w.Close)
		_, err = w.Transaction(t.Context(), "tx")
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestRead(t *testing.T) {
	t.Run("oversized frame drops the connection", func(t *testing.T) {
		srv := newChain(t, 100)
		newTestWatcher(t, srv)
		srv.write(bytes.Repeat([]byte{'a'}, maxFrame+1))
		require.Eventually(
			t, func() bool { return srv.connections() >= 2 }, time.Minute, 10*time.Millisecond,
		)
	})
}

func TestReceive(t *testing.T) {
	first, second := make(chan message, 1), make(chan message, 1)
	s := &session{pending: map[uint64]chan message{1: first, 2: second}}
	err := s.receive(&client{}, []byte(`[{"id":1,"result":"a"},{"id":2,"result":"b"},oops]`))
	require.Error(t, err, "the batch ends on a malformed reply")
	require.Equal(t, json.RawMessage(`"a"`), (<-first).Result)
	require.Equal(t, json.RawMessage(`"b"`), (<-second).Result)
}

func TestRoute(t *testing.T) {
	t.Run("delivers a reply once", func(t *testing.T) {
		id := uint64(1)
		wait := make(chan message, 1)
		s := &session{pending: map[uint64]chan message{id: wait}}
		routed := make(chan struct{})
		go func() {
			defer close(routed)
			for range 3 {
				s.route(&client{}, message{ID: &id})
			}
		}()
		select {
		case <-routed:
		case <-time.After(2 * time.Second):
			require.FailNow(t, "a repeated reply strands the reader")
		}
		require.Len(t, wait, 1)
	})

	t.Run("notification overflow drops the connection", func(t *testing.T) {
		srv := newChain(t, 100)
		w := newTestWatcher(t, srv)
		srv.push("blockchain.unknown", strings.Repeat("a", maxQueuedBytes))
		require.Eventually(
			t, func() bool { return srv.connections() >= 2 }, time.Minute, 10*time.Millisecond,
		)
		w.c.notes.mu.Lock()
		t.Cleanup(w.c.notes.mu.Unlock)
		require.Empty(t, w.c.notes.items)
		require.Zero(t, w.c.notes.bytes)
	})
}

func TestKeepAlive(t *testing.T) {
	t.Run("ping keeps the connection busy", func(t *testing.T) {
		srv := newChain(t, 100)
		w, err := newWatcher(
			srv.url(),
			timings{
				request: time.Second, ping: 20 * time.Millisecond, backoff: 10 * time.Millisecond,
			},
		)
		require.NoError(t, err)
		t.Cleanup(w.Close)
		require.Eventually(
			t, func() bool { return len(srv.paramsOf("server.ping")) >= 3 }, 2*time.Second,
			10*time.Millisecond,
		)
	})

	t.Run("silent server drops the connection", func(t *testing.T) {
		srv := newChain(t, 100)
		srv.silent = "server.ping"
		w, err := newWatcher(
			srv.url(),
			timings{
				request: 50 * time.Millisecond, ping: 20 * time.Millisecond,
				backoff: 10 * time.Millisecond,
			},
		)
		require.NoError(t, err)
		t.Cleanup(w.Close)
		require.Eventually(
			t, func() bool { return srv.connections() >= 2 }, 2*time.Second, 10*time.Millisecond,
		)
	})
}

func TestPush(t *testing.T) {
	q := notifications{wake: make(chan struct{}, 1)}
	n := notification{method: "m", params: make(json.RawMessage, 1<<20)}
	for range maxQueuedBytes / n.size() {
		require.True(t, q.push(n))
	}
	require.False(t, q.push(n), "one more does not fit")
	require.Empty(t, q.items)
	require.Zero(t, q.bytes)

	require.True(t, q.push(n), "the emptied queue takes notifications again")
	_, ok := q.pop(t.Context())
	require.True(t, ok)
	require.Zero(t, q.bytes)
}
