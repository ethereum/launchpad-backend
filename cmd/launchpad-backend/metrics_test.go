package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMetricsMuxPprof(t *testing.T) {
	get := func(withPprof bool, path string) int {
		rec := httptest.NewRecorder()
		metricsMux(newRegistry(), withPprof).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code
	}
	for _, path := range []string{"/debug/pprof/", "/debug/pprof/heap", "/debug/pprof/allocs", "/debug/pprof/goroutine"} {
		if code := get(true, path); code != http.StatusOK {
			t.Errorf("pprof on: GET %s = %d, want 200", path, code)
		}
		if code := get(false, path); code != http.StatusNotFound {
			t.Errorf("pprof off: GET %s = %d, want 404", path, code)
		}
	}
	// The command line can hold a credential passed as a flag.
	if code := get(true, "/debug/pprof/cmdline"); code != http.StatusNotFound {
		t.Errorf("GET /debug/pprof/cmdline = %d, want 404", code)
	}
	for _, withPprof := range []bool{true, false} {
		if code := get(withPprof, "/metrics"); code != http.StatusOK {
			t.Errorf("pprof %v: GET /metrics = %d, want 200", withPprof, code)
		}
	}
}
