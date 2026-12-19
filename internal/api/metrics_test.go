package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ethereum/launchpad-backend/internal/store"
)

func TestHTTPMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := NewHTTPMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /healthz", Health(noIndex{}, 4))
	mux.Handle("/", testServer(t))
	h := m.Middleware(mux)
	for _, path := range []string{
		"/api/v1/epoch/latest",
		"/api/v1/epoch/latest",
		"/api/v1/validator/eth1/" + testAddress,
		"/api/v1/validator/eth1/0x12", // 400: still its operation
		"/api/v1/validator/1," + testPubkey,
		"/nope",
		"/healthz",
	} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}

	want := `
# HELP launchpad_http_requests_total HTTP requests served, by OpenAPI operation and status code.
# TYPE launchpad_http_requests_total counter
launchpad_http_requests_total{code="200",operation="getLatestEpoch"} 2
launchpad_http_requests_total{code="200",operation="getValidators"} 1
launchpad_http_requests_total{code="200",operation="getValidatorsByDepositor"} 1
launchpad_http_requests_total{code="400",operation="getValidatorsByDepositor"} 1
launchpad_http_requests_total{code="404",operation="unknown"} 1
launchpad_http_requests_total{code="200",operation="healthz"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "launchpad_http_requests_total"); err != nil {
		t.Error(err)
	}
	if n := testutil.CollectAndCount(m.duration); n != 5 {
		t.Errorf("%d latency series, want one per operation (5)", n)
	}
}

func TestDepositIndexAge(t *testing.T) {
	d := &fakeDeposits{cursor: &store.Cursor{BlockTime: uint64(testNow.Add(-90 * time.Second).Unix())}} //nolint:gosec // test times are positive
	c := DepositIndexAge(d).(*depositIndexCollector)
	c.now = func() time.Time { return testNow }
	if got := testutil.ToFloat64(c); got != 90 {
		t.Errorf("age %v, want 90", got)
	}
	d.cursor = nil
	if n := testutil.CollectAndCount(c); n != 0 {
		t.Errorf("%d series with no cursor, want none", n)
	}
}

// Every operation's metric label is its operationId in openapi.yaml.
func TestOperationLabelsMatchSpec(t *testing.T) {
	m, err := NewHTTPMetrics(prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	spec, err := os.ReadFile("../../openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for path, op := range map[string]string{
		"/api/v1/epoch/latest":                                   "getLatestEpoch",
		"/api/v1/ethstore/latest":                                "getLatestEthstore",
		"/api/v1/validator/1":                                    "getValidators",
		"/api/v1/validator/" + testPubkey + "/deposits":          "getValidatorDeposits",
		"/api/v1/validator/eth1/" + testAddress:                  "getValidatorsByDepositor",
		"/api/v1/validator/withdrawalCredentials/" + testAddress: "getValidatorsByWithdrawalCredentials",
	} {
		if got := m.operation(httptest.NewRequest(http.MethodGet, path, nil)); got != op {
			t.Errorf("%s: label %q, want %q", path, got, op)
		}
		if !strings.Contains(string(spec), "operationId: "+op+"\n") {
			t.Errorf("openapi.yaml has no operationId %q", op)
		}
	}
}
