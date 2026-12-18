package api

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/gorillamux"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"
)

// HTTPMetrics counts and times requests by OpenAPI operationId, never by
// path: paths hold wallet addresses and pubkeys, which would make the
// label set unbounded and record who looked up which wallet.
type HTTPMetrics struct {
	router   routers.Router
	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
}

// NewHTTPMetrics returns HTTPMetrics whose collectors are registered with
// reg.
func NewHTTPMetrics(reg prometheus.Registerer) (*HTTPMetrics, error) {
	spec, err := GetSwagger()
	if err != nil {
		return nil, fmt.Errorf("load embedded OpenAPI spec: %w", err)
	}
	// Match any host, as the request validator does: the spec's servers
	// are per-network public hostnames.
	spec.Servers = nil
	router, err := gorillamux.NewRouter(spec)
	if err != nil {
		return nil, fmt.Errorf("build OpenAPI router: %w", err)
	}
	m := &HTTPMetrics{
		router: router,
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "launchpad_http_requests_total",
			Help: "HTTP requests served, by OpenAPI operation and status code.",
		}, []string{"operation", "code"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "launchpad_http_request_duration_seconds",
			Help:    "HTTP request latency, by OpenAPI operation.",
			Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5},
		}, []string{"operation"}),
	}
	for _, c := range []prometheus.Collector{m.requests, m.duration} {
		if err := reg.Register(c); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// Middleware records each request that passes through it.
func (m *HTTPMetrics) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		op := m.operation(r)
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		start := time.Now()
		next.ServeHTTP(ww, r)
		code := ww.Status()
		if code == 0 {
			code = http.StatusOK
		}
		m.requests.WithLabelValues(op, strconv.Itoa(code)).Inc()
		m.duration.WithLabelValues(op).Observe(time.Since(start).Seconds())
	})
}

// operation is the request's operationId, healthz or readyz, or "unknown"
// for anything else (including preflights).
func (m *HTTPMetrics) operation(r *http.Request) string {
	switch r.URL.Path {
	case "/healthz":
		return "healthz"
	case "/readyz":
		return "readyz"
	}
	route, _, err := m.router.FindRoute(r)
	if err != nil || route.Operation == nil || route.Operation.OperationID == "" {
		return "unknown"
	}
	// oapi-codegen capitalizes the operationIds in the spec it embeds
	// (getValidators becomes GetValidators). Label with openapi.yaml's.
	id := route.Operation.OperationID
	return strings.ToLower(id[:1]) + id[1:]
}

// depositIndexCollector reports the deposit index's age as api sees it:
// the value its eth1/{address} 503 rule uses. It is read at scrape time,
// and absent while the cursor can't be read.
type depositIndexCollector struct {
	deposits Deposits
	now      func() time.Time
	age      *prometheus.Desc
}

// DepositIndexAge returns a collector for launchpad_deposit_index_age_seconds.
func DepositIndexAge(deposits Deposits) prometheus.Collector {
	return &depositIndexCollector{
		deposits: deposits,
		now:      time.Now,
		age: prometheus.NewDesc("launchpad_deposit_index_age_seconds",
			"Now minus the deposit cursor's block time, as api reads it. Absent while the cursor can't be read.", nil, nil),
	}
}

func (c *depositIndexCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.age }

func (c *depositIndexCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cur, err := c.deposits.Cursor(ctx)
	if err != nil || cur == nil {
		return
	}
	age := c.now().Sub(time.Unix(clampInt64(cur.BlockTime), 0)).Seconds()
	ch <- prometheus.MustNewConstMetric(c.age, prometheus.GaugeValue, age)
}
