package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCORS(t *testing.T) {
	h := CORS([]string{"*"})(newHandler(t, newServer(), noIndex{}))
	tests := []struct {
		name, method, path string
		code               int
	}{
		{"ok", http.MethodGet, "/api/v1/validator/eth1/" + testAddress, http.StatusServiceUnavailable},
		{"validation error", http.MethodGet, "/api/v1/validator/eth1/0x12", http.StatusBadRequest},
		{"not found", http.MethodGet, "/nope", http.StatusNotFound},
	}
	for _, tt := range tests {
		req := httptest.NewRequest(tt.method, tt.path, nil)
		req.Header.Set("Origin", "https://launchpad.ethereum.org")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != tt.code || rr.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Errorf("%s: %d, Access-Control-Allow-Origin %q", tt.name, rr.Code, rr.Header().Get("Access-Control-Allow-Origin"))
		}
	}

	// A preflight is answered without reaching the API.
	req := httptest.NewRequest(http.MethodOptions, "/api/v1/epoch/latest", nil)
	req.Header.Set("Origin", "https://launchpad.ethereum.org")
	req.Header.Set("Access-Control-Request-Method", http.MethodGet)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Header().Get("Access-Control-Allow-Methods") != http.MethodGet {
		t.Errorf("preflight: %d %v", rr.Code, rr.Header())
	}
}

func TestCORSListedOrigins(t *testing.T) {
	h := CORS([]string{"https://launchpad.ethereum.org"})(newHandler(t, newServer(), noIndex{}))
	for origin, want := range map[string]string{
		"https://launchpad.ethereum.org": "https://launchpad.ethereum.org",
		"https://evil.example":           "",
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/epoch/latest", nil)
		req.Header.Set("Origin", origin)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if got := rr.Header().Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("%s: Access-Control-Allow-Origin %q, want %q", origin, got, want)
		}
	}
}
