package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// health serves /healthz and /readyz. They are not part of the
// beaconcha.in contract, so they sit outside the spec-validated router.
type health struct {
	index  IndexSource
	maxLag uint64 // slots
	now    func() time.Time
}

// Health returns a handler for GET /healthz and GET /readyz.
//
// /healthz answers 200 while the process can answer at all: liveness.
// /readyz answers 200 when the beacon index is built, at most maxLag slots
// behind the wall clock, and not optimistic, and 503 with the reason
// otherwise: readiness. Neither depends on Postgres, which only
// validator/eth1/{address} uses.
func Health(index IndexSource, maxLag uint64) http.Handler {
	return newHealth(index, maxLag, time.Now)
}

func newHealth(index IndexSource, maxLag uint64, now func() time.Time) http.Handler {
	h := &health{index: index, maxLag: maxLag, now: now}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeHealth(w, http.StatusOK, "")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if reason := h.notReady(); reason != "" {
			writeHealth(w, http.StatusServiceUnavailable, reason)
			return
		}
		writeHealth(w, http.StatusOK, "")
	})
	return mux
}

// notReady returns why the API isn't ready, or "" if it is.
func (h *health) notReady() string {
	idx := h.index.Current()
	switch {
	case idx == nil:
		return "no beacon index yet"
	case idx.Optimistic:
		return fmt.Sprintf("beacon index at slot %d is optimistic", idx.Slot)
	}
	if behind := idx.SlotsBehind(h.now()); behind > h.maxLag {
		return fmt.Sprintf("beacon index is %d slots behind", behind)
	}
	return ""
}

func writeHealth(w http.ResponseWriter, code int, reason string) {
	body := struct {
		Ready  bool   `json:"ready"`
		Reason string `json:"reason,omitempty"`
	}{Ready: code == http.StatusOK, Reason: reason}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}
