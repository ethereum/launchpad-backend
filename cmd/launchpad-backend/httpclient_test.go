package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/launchpad-backend/internal/depositindexer"
)

func TestHTTPClientRedirects(t *testing.T) {
	var otherHits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		otherHits.Add(1)
	}))
	defer other.Close()

	var gotKey string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
		case "/cross":
			http.Redirect(w, r, other.URL+"/final", http.StatusTemporaryRedirect)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusTemporaryRedirect)
		case "/final":
			gotKey = r.Header.Get("X-API-KEY")
		}
	}))
	defer origin.Close()

	client := newHTTPClient(time.Second)
	get := func(path string) error {
		req, err := http.NewRequest(http.MethodGet, origin.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-API-KEY", "secret")
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}

	if err := get("/same"); err != nil || gotKey != "secret" {
		t.Errorf("same-origin redirect: err %v, key %q", err, gotKey)
	}
	if err := get("/cross"); !errors.Is(err, errCrossOriginRedirect) {
		t.Errorf("cross-origin redirect: err %v, want errCrossOriginRedirect", err)
	}
	if n := otherHits.Load(); n != 0 {
		t.Errorf("other origin got %d requests", n)
	}
	if err := get("/loop"); err == nil {
		t.Error("redirect loop: no error")
	}
}

// The execution client sends JSON-RPC as POST, which Go also follows on a
// 307 or 308.
func TestExecutionRPCRedirects(t *testing.T) {
	var otherHits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		otherHits.Add(1)
	}))
	defer other.Close()

	var gotKey atomic.Value
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, "/rpc", http.StatusTemporaryRedirect)
		case "/cross":
			http.Redirect(w, r, other.URL+"/rpc", http.StatusTemporaryRedirect)
		case "/rpc":
			gotKey.Store(r.Header.Get("X-API-Key"))
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`)
		}
	}))
	defer origin.Close()

	ctx := context.Background()
	headers := map[string]string{"X-API-Key": "secret"}
	chainID := func(path string) (uint64, error) {
		el, err := depositindexer.DialRPC(ctx, origin.URL+path, headers, newHTTPClient(time.Second), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer el.Close()
		return el.ChainID(ctx)
	}

	if id, err := chainID("/same"); err != nil || id != 1 || gotKey.Load() != "secret" {
		t.Errorf("same-origin redirect: id %d, err %v, key %v", id, err, gotKey.Load())
	}
	if _, err := chainID("/cross"); err == nil {
		t.Error("cross-origin redirect: no error")
	}
	if n := otherHits.Load(); n != 0 {
		t.Errorf("other origin got %d requests", n)
	}
}
