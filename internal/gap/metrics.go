package gap

import (
	"context"
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ethereum/launchpad-backend/internal/execution"
)

type metrics struct {
	valid     *prometheus.Desc
	blocks    *prometheus.Desc
	headAge   *prometheus.Desc
	rpcErrors *prometheus.CounterVec
}

func newMetrics() *metrics {
	return &metrics{
		valid: prometheus.NewDesc("launchpad_deposit_gap_valid",
			"1 when the deposit gap reaches the index's coverage hash, otherwise 0.", nil, nil),
		blocks: prometheus.NewDesc("launchpad_deposit_gap_blocks",
			"Execution blocks in the current deposit gap.", nil, nil),
		headAge: prometheus.NewDesc("launchpad_execution_head_age_seconds",
			"Now minus the deposit gap's execution head timestamp.", nil, nil),
		rpcErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "launchpad_execution_rpc_errors_total",
			Help: "Failed execution node JSON-RPC calls, by method.",
		}, []string{"method"}),
	}
}

// Collectors returns the gap's metrics, for registration.
func (g *Gap) Collectors() []prometheus.Collector {
	return []prometheus.Collector{snapshotCollector{g: g, now: time.Now}, g.metrics.rpcErrors}
}

// snapshotCollector reports the current Snapshot at scrape time, so the
// head age keeps rising if refreshes stop. It reports nothing before the
// first Snapshot.
type snapshotCollector struct {
	g   *Gap
	now func() time.Time
}

func (c snapshotCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.g.metrics.valid
	ch <- c.g.metrics.blocks
	ch <- c.g.metrics.headAge
}

func (c snapshotCollector) Collect(ch chan<- prometheus.Metric) {
	s := c.g.Current()
	if s == nil {
		return
	}
	m := c.g.metrics
	valid := 0.0
	if s.Valid {
		valid = 1
	}
	ch <- prometheus.MustNewConstMetric(m.valid, prometheus.GaugeValue, valid)
	ch <- prometheus.MustNewConstMetric(m.blocks, prometheus.GaugeValue, float64(s.Blocks))
	ch <- prometheus.MustNewConstMetric(m.headAge, prometheus.GaugeValue, c.now().Sub(s.HeadTime()).Seconds())
}

// HeadTime is the execution head's timestamp.
func (s *Snapshot) HeadTime() time.Time {
	return time.Unix(int64(s.Head.Time), 0) //nolint:gosec // block timestamps are far below 2^63
}

// instrumented counts an Execution's failed calls by JSON-RPC method.
type instrumented struct {
	Execution
	errors *prometheus.CounterVec
}

func (e instrumented) count(method string, err error) {
	// A missing block is an answer, not a failure; shutdown isn't either.
	if err != nil && !errors.Is(err, execution.ErrNotFound) &&
		err != context.Canceled { //nolint:errorlint // only a bare context error is shutdown
		e.errors.WithLabelValues(method).Inc()
	}
}

func (e instrumented) LatestHeader(ctx context.Context) (execution.Header, error) {
	h, err := e.Execution.LatestHeader(ctx)
	e.count("eth_getBlockByNumber", err)
	return h, err
}

func (e instrumented) HeaderByHash(ctx context.Context, hash [32]byte) (execution.Header, error) {
	h, err := e.Execution.HeaderByHash(ctx, hash)
	e.count("eth_getBlockByHash", err)
	return h, err
}

func (e instrumented) LogsByBlockHash(ctx context.Context, contract [20]byte, topic [32]byte, hash [32]byte) ([]execution.Log, error) {
	logs, err := e.Execution.LogsByBlockHash(ctx, contract, topic, hash)
	e.count("eth_getLogs", err)
	return logs, err
}
