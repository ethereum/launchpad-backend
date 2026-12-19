package execution

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"
)

// rpcServer answers single JSON-RPC calls with canned results keyed by
// method, and records the params of each call.
type rpcServer struct {
	mu      sync.Mutex
	results map[string]any
	params  map[string]json.RawMessage
}

func (s *rpcServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.params[req.Method] = req.Params
	result := s.results[req.Method]
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}

func dial(t *testing.T, results map[string]any) (*RPC, *rpcServer) {
	t.Helper()
	s := &rpcServer{results: results, params: map[string]json.RawMessage{}}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	r, err := DialRPC(context.Background(), srv.URL, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r, s
}

const (
	hashA = "0xaa00000000000000000000000000000000000000000000000000000000000000"
	hashB = "0xbb00000000000000000000000000000000000000000000000000000000000000"
)

var header = map[string]any{"number": "0x10", "hash": hashA, "parentHash": hashB, "timestamp": "0x64"}

func TestLatestHeader(t *testing.T) {
	r, s := dial(t, map[string]any{"eth_getBlockByNumber": header})
	h, err := r.LatestHeader(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := Header{Number: 16, Hash: [32]byte{0xaa}, ParentHash: [32]byte{0xbb}, Time: 100}
	if h != want {
		t.Errorf("got %+v, want %+v", h, want)
	}
	if got := string(s.params["eth_getBlockByNumber"]); got != `["latest",false]` {
		t.Errorf("params = %s", got)
	}
}

func TestHeaderByHash(t *testing.T) {
	r, s := dial(t, map[string]any{"eth_getBlockByHash": header})
	h, err := r.HeaderByHash(context.Background(), [32]byte{0xaa})
	if err != nil {
		t.Fatal(err)
	}
	if h.Number != 16 {
		t.Errorf("number = %d", h.Number)
	}
	if got := string(s.params["eth_getBlockByHash"]); got != `["`+hashA+`",false]` {
		t.Errorf("params = %s", got)
	}
	if _, err := r.HeaderByHash(context.Background(), [32]byte{0xcc}); err == nil {
		t.Error("accepted a block with another hash")
	}
}

func TestHeaderNotFound(t *testing.T) {
	r, _ := dial(t, map[string]any{"eth_getBlockByHash": nil})
	if _, err := r.HeaderByHash(context.Background(), [32]byte{0xaa}); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestLogsByBlockHash(t *testing.T) {
	r, s := dial(t, map[string]any{"eth_getLogs": []map[string]any{{
		"blockNumber":     "0x10",
		"blockHash":       hashA,
		"transactionHash": hashB,
		"logIndex":        "0x2",
		"data":            "0x0102",
	}}})
	logs, err := r.LogsByBlockHash(context.Background(), [20]byte{0x11}, [32]byte{0x22}, [32]byte{0xaa})
	if err != nil {
		t.Fatal(err)
	}
	want := []Log{{BlockNumber: 16, BlockHash: [32]byte{0xaa}, TxHash: [32]byte{0xbb}, LogIndex: 2, Data: []byte{1, 2}}}
	if !reflect.DeepEqual(logs, want) {
		t.Errorf("got %+v, want %+v", logs, want)
	}
	var params []map[string]any
	if err := json.Unmarshal(s.params["eth_getLogs"], &params); err != nil {
		t.Fatal(err)
	}
	// A block-hash filter must not also carry a range.
	if len(params) != 1 || params[0]["blockHash"] != hashA || params[0]["fromBlock"] != nil {
		t.Errorf("filter = %v", params)
	}
}

// A node that never answers fails each call after the timeout, single and
// batched alike, instead of hanging.
func TestRPCTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release) // runs first, so Close doesn't wait on the handlers

	r, err := DialRPC(context.Background(), srv.URL, nil, nil, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	calls := map[string]func(context.Context) error{
		"single": func(ctx context.Context) error { _, err := r.BlockNumber(ctx); return err },
		"batch":  func(ctx context.Context) error { _, err := r.Headers(ctx, []uint64{1, 2}); return err },
	}
	for name, call := range calls {
		start := time.Now()
		err := call(context.Background())
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: err %v, want a deadline error", name, err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s: took %v", name, d)
		}
	}
}
