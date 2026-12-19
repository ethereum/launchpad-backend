package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/launchpad-backend/internal/beacon"
)

const (
	testPubkey  = "0xa1d1ad0714035353258038e964ae9675dc0252ee22cea896825c01458e1807bfad2f9969338798548d9858a571f7425c"
	testAddress = "0x00000000219ab540356cBB839Cbe05303d7705Fa"
)

// recorder embeds the stub Server and records which operation was invoked.
type recorder struct {
	*Server
	called string
}

func (r *recorder) GetLatestEpoch(ctx context.Context, req GetLatestEpochRequestObject) (GetLatestEpochResponseObject, error) {
	r.called = "GetLatestEpoch"
	return r.Server.GetLatestEpoch(ctx, req)
}

func (r *recorder) GetLatestEthstore(ctx context.Context, req GetLatestEthstoreRequestObject) (GetLatestEthstoreResponseObject, error) {
	r.called = "GetLatestEthstore"
	return r.Server.GetLatestEthstore(ctx, req)
}

func (r *recorder) GetValidators(ctx context.Context, req GetValidatorsRequestObject) (GetValidatorsResponseObject, error) {
	r.called = "GetValidators"
	return r.Server.GetValidators(ctx, req)
}

func (r *recorder) GetValidatorDeposits(ctx context.Context, req GetValidatorDepositsRequestObject) (GetValidatorDepositsResponseObject, error) {
	r.called = "GetValidatorDeposits"
	return r.Server.GetValidatorDeposits(ctx, req)
}

func (r *recorder) GetValidatorsByDepositor(ctx context.Context, req GetValidatorsByDepositorRequestObject) (GetValidatorsByDepositorResponseObject, error) {
	r.called = "GetValidatorsByDepositor"
	return r.Server.GetValidatorsByDepositor(ctx, req)
}

func (r *recorder) GetValidatorsByWithdrawalCredentials(ctx context.Context, req GetValidatorsByWithdrawalCredentialsRequestObject) (GetValidatorsByWithdrawalCredentialsResponseObject, error) {
	r.called = "GetValidatorsByWithdrawalCredentials"
	return r.Server.GetValidatorsByWithdrawalCredentials(ctx, req)
}

func do(t *testing.T, h http.Handler, path string) (int, ErrorEnvelope) {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
	body, _ := io.ReadAll(rr.Body)
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("%s: Content-Type %q, body %s", path, ct, body)
	}
	var env ErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("%s: body is not an envelope: %v: %s", path, err, body)
	}
	return rr.Code, env
}

// noIndex is an IndexSource before the first index is built.
type noIndex struct{}

func (noIndex) Current() *beacon.Index { return nil }

var routes = []struct {
	path     string
	want     string
	useIndex bool
}{
	{"/api/v1/epoch/latest", "GetLatestEpoch", true},
	{"/api/v1/ethstore/latest", "GetLatestEthstore", true},
	{"/api/v1/validator/123456", "GetValidators", true},
	{"/api/v1/validator/1,2," + testPubkey, "GetValidators", true},
	{"/api/v1/validator/" + testPubkey + "/deposits", "GetValidatorDeposits", false},
	{"/api/v1/validator/eth1/" + testAddress, "GetValidatorsByDepositor", true},
	{"/api/v1/validator/withdrawalCredentials/" + testAddress + "?limit=100&offset=200", "GetValidatorsByWithdrawalCredentials", true},
}

// TestRoutes checks that each path reaches its operation and answers 200.
func TestRoutes(t *testing.T) {
	idx := testIndex(t)
	index := staticIndex{idx}
	for _, tt := range routes {
		t.Run(tt.want, func(t *testing.T) {
			rec := &recorder{Server: newServer()}
			rec.gap = staticGap{freshSnapshot(idx, time.Now())}
			code, _ := do(t, newHandler(t, rec, index), tt.path)
			if rec.called != tt.want {
				t.Errorf("%s routed to %q, want %q", tt.path, rec.called, tt.want)
			}
			if want := http.StatusOK; code != want {
				t.Errorf("status %d, want %d", code, want)
			}
		})
	}
}

// TestIndexNotReady checks that, before the first index, the middleware
// answers 503 for the operations that read it without calling them, and
// leaves the others alone. The deposits endpoint answers 503 itself: with
// no index there is no gap snapshot.
func TestIndexNotReady(t *testing.T) {
	for _, tt := range routes {
		t.Run(tt.want, func(t *testing.T) {
			rec := &recorder{Server: newServer()}
			code, env := do(t, newHandler(t, rec, noIndex{}), tt.path)
			if !tt.useIndex {
				if code != http.StatusServiceUnavailable || rec.called != tt.want {
					t.Errorf("got %d, called %q", code, rec.called)
				}
				return
			}
			if code != http.StatusServiceUnavailable {
				t.Errorf("status %d, want 503", code)
			}
			if rec.called != "" {
				t.Errorf("%s was called with no index", rec.called)
			}
			if env.Status != "ERROR: beacon index not ready" || env.Data != nil {
				t.Errorf("envelope %+v", env)
			}
		})
	}
}

// TestIndexOperationsMatchRoutes keeps indexOperations in step with the
// operations that read the index.
func TestIndexOperationsMatchRoutes(t *testing.T) {
	want := map[string]bool{}
	for _, r := range routes {
		if r.useIndex {
			want[r.want] = true
		}
	}
	if fmt.Sprint(want) != fmt.Sprint(indexOperations) {
		t.Errorf("indexOperations %v, want %v", indexOperations, want)
	}
}

func TestErrorsUseEnvelope(t *testing.T) {
	h := newHandler(t, newServer(), noIndex{})
	tests := []struct {
		path string
		code int
	}{
		{"/nope", http.StatusNotFound},
		{"/api/v1/validator/withdrawalCredentials/" + testAddress + "?limit=abc", http.StatusBadRequest},
	}
	for _, tt := range tests {
		code, env := do(t, h, tt.path)
		if code != tt.code {
			t.Errorf("%s: status %d, want %d", tt.path, code, tt.code)
		}
		if !strings.HasPrefix(env.Status, "ERROR: ") || env.Data != nil {
			t.Errorf("%s: envelope %+v", tt.path, env)
		}
	}
}

func newHandler(t *testing.T, s StrictServerInterface, index IndexSource) http.Handler {
	t.Helper()
	h, err := NewHandler(s, index, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func repeat(item string, n int) string {
	items := make([]string, n)
	for i := range items {
		items[i] = item
	}
	return strings.Join(items, ",")
}

func TestRequestValidation(t *testing.T) {
	index := staticIndex{testIndex(t)}
	bareUpperPubkey := strings.ToUpper(strings.TrimPrefix(testPubkey, "0x"))
	credentials := "0x010000000000000000000000" + strings.TrimPrefix(testAddress, "0x")
	tests := []struct {
		name  string
		path  string
		valid bool
	}{
		{"index", "/api/v1/validator/123456", true},
		{"mixed indices and pubkeys", "/api/v1/validator/1,2," + testPubkey, true},
		{"bare uppercase pubkey", "/api/v1/validator/" + bareUpperPubkey, true},
		{"100 items", "/api/v1/validator/" + repeat("1", 100), true},
		{"101 items", "/api/v1/validator/" + repeat("1", 101), false},
		{"bad hex", "/api/v1/validator/0xzz", false},
		{"uppercase 0X prefix", "/api/v1/validator/0X" + strings.TrimPrefix(testPubkey, "0x"), false},
		{"short pubkey", "/api/v1/validator/" + testPubkey[:96], false},
		{"negative index", "/api/v1/validator/-1", false},
		{"one bad item", "/api/v1/validator/1,abc", false},

		{"deposits bare pubkey", "/api/v1/validator/" + bareUpperPubkey + "/deposits", true},
		{"deposits 100 pubkeys", "/api/v1/validator/" + repeat(testPubkey, 100) + "/deposits", true},
		{"deposits 101 pubkeys", "/api/v1/validator/" + repeat(testPubkey, 101) + "/deposits", false},
		{"deposits index not pubkey", "/api/v1/validator/123/deposits", false},
		{"deposits uppercase 0X prefix", "/api/v1/validator/0X" + strings.TrimPrefix(testPubkey, "0x") + "/deposits", false},

		{"eth1 checksummed", "/api/v1/validator/eth1/" + testAddress, true},
		{"eth1 bare", "/api/v1/validator/eth1/" + strings.TrimPrefix(testAddress, "0x"), true},
		{"eth1 short", "/api/v1/validator/eth1/0x1234", false},
		{"eth1 uppercase 0X prefix", "/api/v1/validator/eth1/0X" + strings.TrimPrefix(testAddress, "0x"), false},
		{"eth1 limit 200", "/api/v1/validator/eth1/" + testAddress + "?limit=200", true},
		{"eth1 limit 201", "/api/v1/validator/eth1/" + testAddress + "?limit=201", false},

		{"wc address", "/api/v1/validator/withdrawalCredentials/" + testAddress, true},
		{"wc credentials", "/api/v1/validator/withdrawalCredentials/" + credentials, true},
		{"wc 31 bytes", "/api/v1/validator/withdrawalCredentials/" + credentials[:64], false},
		{"wc uppercase 0X prefix", "/api/v1/validator/withdrawalCredentials/0X" + strings.TrimPrefix(testAddress, "0x"), false},
		{"wc limit 0", "/api/v1/validator/withdrawalCredentials/" + testAddress + "?limit=0", false},
		{"wc limit 201", "/api/v1/validator/withdrawalCredentials/" + testAddress + "?limit=201", false},
		{"wc offset -1", "/api/v1/validator/withdrawalCredentials/" + testAddress + "?offset=-1", false},
		{"wc limit and offset", "/api/v1/validator/withdrawalCredentials/" + testAddress + "?limit=100&offset=300", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recorder{Server: newServer()}
			code, env := do(t, newHandler(t, rec, index), tt.path)
			if tt.valid {
				if code == http.StatusBadRequest || rec.called == "" {
					t.Errorf("valid request rejected: %d %s", code, env.Status)
				}
				return
			}
			if code != http.StatusBadRequest {
				t.Errorf("status %d, want 400 (%s)", code, env.Status)
			}
			if rec.called != "" {
				t.Errorf("invalid request reached %s", rec.called)
			}
			if !strings.HasPrefix(env.Status, "ERROR: ") || env.Data != nil {
				t.Errorf("envelope %+v", env)
			}
			if strings.Contains(env.Status, "\n") || len(env.Status) > 200 {
				t.Errorf("message is not one short line: %q", env.Status)
			}
		})
	}
}

// failing answers every GetValidators call with an unexpected error.
type failing struct{ *Server }

func (failing) GetValidators(context.Context, GetValidatorsRequestObject) (GetValidatorsResponseObject, error) {
	return nil, errors.New("boom")
}

func TestUnexpectedErrorLogsRouteNotPath(t *testing.T) {
	var logs strings.Builder
	h, err := NewHandler(failing{newServer()}, staticIndex{testIndex(t)}, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := do(t, h, "/api/v1/validator/"+testPubkey); code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", code)
	}
	if !strings.Contains(logs.String(), "route=/api/v1/validator/{indexOrPubkey}") {
		t.Errorf("log has no route pattern: %s", logs.String())
	}
	if strings.Contains(logs.String(), strings.TrimPrefix(testPubkey, "0x")) {
		t.Errorf("log has the pubkey: %s", logs.String())
	}
}
