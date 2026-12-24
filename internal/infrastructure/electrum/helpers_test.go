package electrum

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/stretchr/testify/require"
)

var fast = timings{request: 2 * time.Second, ping: time.Hour, backoff: 10 * time.Millisecond}

func next(t *testing.T, sub ports.ChainSubscription) ports.ChainEvent {
	t.Helper()
	select {
	case ev := <-sub.Events():
		return ev
	case <-time.After(3 * time.Second):
		require.FailNow(t, "no event")
		return ports.ChainEvent{}
	}
}

func scriptHashOf(t *testing.T, script string) string {
	t.Helper()
	h, err := scriptHash(script)
	if err != nil {
		return script
	}
	return h
}

func newTestWatcher(t *testing.T, srv *server) *Watcher {
	t.Helper()
	w, err := newWatcher(srv.url(), fast)
	require.NoError(t, err)
	t.Cleanup(w.Close)
	return w
}

type server struct {
	handle func(method string, params []any) (any, *rpcError)
	addrs  string

	mu      sync.Mutex
	ln      net.Listener
	conns   []net.Conn
	opened  int
	calls   []recorded
	batches []int

	height     int64
	status     map[string]any
	headersHex string
	silent     string
}

type recorded struct {
	method string
	params []any
}

func newServer(t *testing.T, handle func(string, []any) (any, *rpcError)) *server {
	t.Helper()
	s := &server{handle: handle}
	s.listen()
	t.Cleanup(func() { s.stopListening(); s.drop() })
	return s
}

func newChain(t *testing.T, height int64) *server {
	t.Helper()
	var s *server
	s = newServer(t, func(method string, params []any) (any, *rpcError) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch method {
		case "server.version":
			return []string{"fake", "1.4"}, nil
		case "server.ping":
			return nil, nil
		case "blockchain.headers.subscribe":
			return map[string]any{"height": s.height, "hex": ""}, nil
		case "blockchain.block.headers":
			if s.headersHex != "" {
				return map[string]any{"count": 1, "hex": s.headersHex}, nil
			}
			start, count := int64(params[0].(float64)), int64(params[1].(float64))
			var raw []byte
			for h := start; h < start+count; h++ {
				header := make([]byte, headerSize)
				binary.LittleEndian.PutUint32(header[timeOffset:], uint32(1_700_000_000+h*10))
				raw = append(raw, header...)
			}
			return map[string]any{"count": count, "hex": hex.EncodeToString(raw)}, nil
		case "blockchain.scripthash.subscribe":
			return s.status[params[0].(string)], nil
		}
		return nil, nil
	})
	s.height = height
	s.status = map[string]any{}
	return s
}

func (s *server) url() string  { return "tcp://" + s.addr() }
func (s *server) addr() string { return s.addrs }

func (s *server) listen() {
	s.mu.Lock()
	defer s.mu.Unlock()
	addr := s.addrs
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		panic(err)
	}
	s.ln, s.addrs = ln, ln.Addr().String()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, conn)
			s.opened++
			s.mu.Unlock()
			go s.serve(conn)
		}
	}()
}

func (s *server) stopListening() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln != nil {
		_ = s.ln.Close()
	}
}

func (s *server) serve(conn net.Conn) {
	var wmu sync.Mutex
	write := func(v any) {
		raw, _ := json.Marshal(v)
		wmu.Lock()
		defer wmu.Unlock()
		_, _ = conn.Write(append(raw, '\n'))
	}
	r := bufio.NewReader(conn)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		if line[0] == '[' {
			var reqs []request
			_ = json.Unmarshal(line, &reqs)
			s.mu.Lock()
			s.batches = append(s.batches, len(reqs))
			s.mu.Unlock()
			replies := make([]any, 0, len(reqs))
			for _, req := range reqs {
				replies = append(replies, s.answer(req))
			}
			write(replies)
			continue
		}
		var req request
		_ = json.Unmarshal(line, &req)
		go func() {
			if reply := s.answer(req); reply != nil {
				write(reply)
			}
		}()
	}
}

func (s *server) answer(req request) map[string]any {
	s.mu.Lock()
	s.calls = append(s.calls, recorded{req.Method, req.Params})
	silent := s.silent
	s.mu.Unlock()
	if req.Method == silent {
		return nil
	}
	result, rpcErr := s.handle(req.Method, req.Params)
	if rpcErr != nil {
		return map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": rpcErr}
	}
	return map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}
}

func (s *server) push(method string, params ...any) {
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	s.write(append(raw, '\n'))
}

func (s *server) write(raw []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conns {
		_, _ = c.Write(raw)
	}
}

func (s *server) drop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conns {
		_ = c.Close()
	}
	s.conns = nil
}

func (s *server) setStatus(hash string, status any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status[hash] = status
}

func (s *server) connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opened
}

func (s *server) batchSizes() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.batches)
}

func (s *server) paramsOf(method string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range s.calls {
		if c.method == method {
			out = append(out, fmt.Sprint(c.params[0:min(1, len(c.params))]...))
		}
	}
	return out
}
