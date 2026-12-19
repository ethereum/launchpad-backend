package depositindexer

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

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
