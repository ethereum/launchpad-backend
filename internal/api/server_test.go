package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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

func TestRoutesReachTheirStubs(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{"/api/v1/epoch/latest", "GetLatestEpoch"},
		{"/api/v1/ethstore/latest", "GetLatestEthstore"},
		{"/api/v1/validator/123456", "GetValidators"},
		{"/api/v1/validator/1,2," + testPubkey, "GetValidators"},
		{"/api/v1/validator/" + testPubkey + "/deposits", "GetValidatorDeposits"},
		{"/api/v1/validator/eth1/" + testAddress, "GetValidatorsByDepositor"},
		{"/api/v1/validator/withdrawalCredentials/" + testAddress + "?limit=100&offset=200", "GetValidatorsByWithdrawalCredentials"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			rec := &recorder{Server: NewServer(nil)}
			code, env := do(t, newHandler(t, rec), tt.path)
			if rec.called != tt.want {
				t.Errorf("%s routed to %q, want %q", tt.path, rec.called, tt.want)
			}
			if code != http.StatusNotImplemented {
				t.Errorf("status %d, want 501", code)
			}
			if env.Status != "ERROR: not implemented" || env.Data != nil {
				t.Errorf("envelope %+v", env)
			}
		})
	}
}

func TestErrorsUseEnvelope(t *testing.T) {
	h := newHandler(t, NewServer(nil))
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

func newHandler(t *testing.T, s StrictServerInterface) http.Handler {
	t.Helper()
	h, err := NewHandler(s, slog.New(slog.DiscardHandler))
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
		{"short pubkey", "/api/v1/validator/" + testPubkey[:96], false},
		{"negative index", "/api/v1/validator/-1", false},
		{"one bad item", "/api/v1/validator/1,abc", false},

		{"deposits bare pubkey", "/api/v1/validator/" + bareUpperPubkey + "/deposits", true},
		{"deposits 100 pubkeys", "/api/v1/validator/" + repeat(testPubkey, 100) + "/deposits", true},
		{"deposits 101 pubkeys", "/api/v1/validator/" + repeat(testPubkey, 101) + "/deposits", false},
		{"deposits index not pubkey", "/api/v1/validator/123/deposits", false},

		{"eth1 checksummed", "/api/v1/validator/eth1/" + testAddress, true},
		{"eth1 bare", "/api/v1/validator/eth1/" + strings.TrimPrefix(testAddress, "0x"), true},
		{"eth1 short", "/api/v1/validator/eth1/0x1234", false},
		{"eth1 limit 200", "/api/v1/validator/eth1/" + testAddress + "?limit=200", true},
		{"eth1 limit 201", "/api/v1/validator/eth1/" + testAddress + "?limit=201", false},

		{"wc address", "/api/v1/validator/withdrawalCredentials/" + testAddress, true},
		{"wc credentials", "/api/v1/validator/withdrawalCredentials/" + credentials, true},
		{"wc 31 bytes", "/api/v1/validator/withdrawalCredentials/" + credentials[:64], false},
		{"wc limit 0", "/api/v1/validator/withdrawalCredentials/" + testAddress + "?limit=0", false},
		{"wc limit 201", "/api/v1/validator/withdrawalCredentials/" + testAddress + "?limit=201", false},
		{"wc offset -1", "/api/v1/validator/withdrawalCredentials/" + testAddress + "?offset=-1", false},
		{"wc limit and offset", "/api/v1/validator/withdrawalCredentials/" + testAddress + "?limit=100&offset=300", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recorder{Server: NewServer(nil)}
			code, env := do(t, newHandler(t, rec), tt.path)
			if tt.valid {
				if code != http.StatusNotImplemented || rec.called == "" {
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
