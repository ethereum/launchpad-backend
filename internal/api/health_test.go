package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHealth(t *testing.T) {
	built := testIndex(t)
	built.SlotDuration = 12 * time.Second
	// The wall clock at the start of the index's slot.
	slotTime := built.GenesisTime.Add(time.Duration(handlerEpoch*slotsPerEpoch+3) * built.SlotDuration)
	optimistic := *built
	optimistic.Optimistic = true

	tests := []struct {
		name  string
		index IndexSource
		now   time.Time
		code  int
		body  string
	}{
		{"no index", noIndex{}, slotTime, 503, `{"ready":false,"reason":"no beacon index yet"}`},
		{"within lag", staticIndex{built}, slotTime.Add(4 * built.SlotDuration), 200, `{"ready":true}`},
		{"behind", staticIndex{built}, slotTime.Add(5 * built.SlotDuration), 503, `{"ready":false,"reason":"beacon index is 5 slots behind"}`},
		{"optimistic", staticIndex{&optimistic}, slotTime, 503, `{"ready":false,"reason":"beacon index at slot 32003 is optimistic"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHealth(tt.index, 4, func() time.Time { return tt.now })
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if rr.Code != tt.code || strings.TrimSpace(rr.Body.String()) != tt.body {
				t.Errorf("readyz: %d %s, want %d %s", rr.Code, rr.Body, tt.code, tt.body)
			}
			// Liveness never depends on the index.
			rr = httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			if rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != `{"ready":true}` {
				t.Errorf("healthz: %d %s", rr.Code, rr.Body)
			}
		})
	}
}
