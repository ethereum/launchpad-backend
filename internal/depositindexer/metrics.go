package depositindexer

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ethereum/launchpad-backend/internal/execution"
	"github.com/ethereum/launchpad-backend/internal/store"
)

// metrics are the indexer's Prometheus metrics.
type metrics struct {
	cursorBlock prometheus.Gauge
	headLag     prometheus.Gauge
	indexed     prometheus.Counter
	rewinds     prometheus.Counter
	rpcErrors   *prometheus.CounterVec
	// cursorTime is the cursor block's unix time, 0 before the first
	// cursor. The age is computed from it at scrape time.
	cursorTime atomic.Int64
	cursorAge  *prometheus.Desc
}

func newMetrics() *metrics {
	return &metrics{
		cursorBlock: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "launchpad_deposit_cursor_block",
			Help: "Last indexed execution block.",
		}),
		headLag: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "launchpad_deposit_head_lag_blocks",
			Help: "Execution head minus the cursor block. Stays near confirmations when keeping up.",
		}),
		indexed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "launchpad_deposits_indexed_total",
			Help: "Deposit rows inserted.",
		}),
		rewinds: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "launchpad_deposit_reorg_rewinds_total",
			Help: "Reorg rewinds performed.",
		}),
		rpcErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "launchpad_execution_rpc_errors_total",
			Help: "Failed execution node JSON-RPC calls, by method.",
		}, []string{"method"}),
		cursorAge: prometheus.NewDesc("launchpad_deposit_cursor_age_seconds",
			"Now minus the cursor block's time. Absent before the first cursor.", nil, nil),
	}
}

// setCursor records the cursor and the head it was compared with.
func (m *metrics) setCursor(c *store.Cursor, head uint64) {
	if c == nil {
		return
	}
	m.cursorBlock.Set(float64(c.BlockNumber))
	m.cursorTime.Store(int64(min(c.BlockTime, 1<<62)))
	if head >= c.BlockNumber {
		m.headLag.Set(float64(head - c.BlockNumber))
	}
}

// Collectors returns the Indexer's metrics, for registering.
func (x *Indexer) Collectors() []prometheus.Collector {
	m := x.metrics
	return []prometheus.Collector{m.cursorBlock, m.headLag, m.indexed, m.rewinds, m.rpcErrors, cursorAgeCollector{m, time.Now}}
}

type cursorAgeCollector struct {
	m   *metrics
	now func() time.Time
}

func (c cursorAgeCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.m.cursorAge }

func (c cursorAgeCollector) Collect(ch chan<- prometheus.Metric) {
	t := c.m.cursorTime.Load()
	if t == 0 {
		return
	}
	ch <- prometheus.MustNewConstMetric(c.m.cursorAge, prometheus.GaugeValue, c.now().Sub(time.Unix(t, 0)).Seconds())
}

// instrumented counts an Execution's failed calls by JSON-RPC method.
type instrumented struct {
	Execution
	errors *prometheus.CounterVec
}

func (e instrumented) count(method string, err error) {
	if err != nil && !isCanceled(err) {
		e.errors.WithLabelValues(method).Inc()
	}
}

func isCanceled(err error) bool {
	return err == context.Canceled || err == context.DeadlineExceeded //nolint:errorlint // only bare context errors are shutdown
}

func (e instrumented) ChainID(ctx context.Context) (uint64, error) {
	v, err := e.Execution.ChainID(ctx)
	e.count("eth_chainId", err)
	return v, err
}

func (e instrumented) BlockNumber(ctx context.Context) (uint64, error) {
	v, err := e.Execution.BlockNumber(ctx)
	e.count("eth_blockNumber", err)
	return v, err
}

func (e instrumented) Headers(ctx context.Context, numbers []uint64) ([]execution.Header, error) {
	v, err := e.Execution.Headers(ctx, numbers)
	e.count("eth_getBlockByNumber", err)
	return v, err
}

func (e instrumented) Logs(ctx context.Context, contract [20]byte, topic [32]byte, from, to uint64) ([]execution.Log, error) {
	v, err := e.Execution.Logs(ctx, contract, topic, from, to)
	e.count("eth_getLogs", err)
	return v, err
}

func (e instrumented) Senders(ctx context.Context, txs [][32]byte) ([][20]byte, error) {
	v, err := e.Execution.Senders(ctx, txs)
	e.count("eth_getTransactionByHash", err)
	return v, err
}
