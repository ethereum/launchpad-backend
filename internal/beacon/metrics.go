package beacon

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// indexerMetrics are the Indexer's event metrics. The index's own state is
// read at scrape time by indexCollector.
type indexerMetrics struct {
	seconds  *prometheus.HistogramVec
	failures prometheus.Counter
}

func newIndexerMetrics() indexerMetrics {
	return indexerMetrics{
		seconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "launchpad_beacon_index_build_seconds",
			Help:    "Time to fetch a beacon state (phase=fetch) and build its index (phase=build).",
			Buckets: []float64{.25, .5, 1, 2, 4, 8, 12, 16, 24, 32, 48, 64, 96, 128},
		}, []string{"phase"}),
		failures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "launchpad_beacon_state_fetch_failures_total",
			Help: "Failed beacon state fetches or builds. The previous index stays in place.",
		}),
	}
}

// Collectors returns the Indexer's metrics, for registering.
func (i *Indexer) Collectors() []prometheus.Collector {
	return []prometheus.Collector{i.metrics.seconds, i.metrics.failures, newIndexCollector(i, time.Now)}
}

// indexCollector reports the current index at scrape time, so its age keeps
// rising if updates stop.
type indexCollector struct {
	source                       interface{ Current() *Index }
	now                          func() time.Time
	ready, slot, age, validators *prometheus.Desc
}

func newIndexCollector(source interface{ Current() *Index }, now func() time.Time) *indexCollector {
	return &indexCollector{
		source: source,
		now:    now,
		ready:  prometheus.NewDesc("launchpad_beacon_index_ready", "1 once the first beacon index is built, otherwise 0.", nil, nil),
		slot:   prometheus.NewDesc("launchpad_beacon_index_slot", "Slot of the current beacon index.", nil, nil),
		age: prometheus.NewDesc("launchpad_beacon_index_age_seconds",
			"Now minus the start of the indexed slot. Absent until the first index.", nil, nil),
		validators: prometheus.NewDesc("launchpad_beacon_index_validators", "Validators in the current beacon index.", nil, nil),
	}
}

func (c *indexCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.ready
	ch <- c.slot
	ch <- c.age
	ch <- c.validators
}

func (c *indexCollector) Collect(ch chan<- prometheus.Metric) {
	idx := c.source.Current()
	if idx == nil {
		ch <- prometheus.MustNewConstMetric(c.ready, prometheus.GaugeValue, 0)
		return
	}
	ch <- prometheus.MustNewConstMetric(c.ready, prometheus.GaugeValue, 1)
	ch <- prometheus.MustNewConstMetric(c.slot, prometheus.GaugeValue, float64(idx.Slot))
	ch <- prometheus.MustNewConstMetric(c.validators, prometheus.GaugeValue, float64(idx.ValidatorCount()))
	if idx.SlotDuration > 0 {
		slotStart := idx.GenesisTime.Add(time.Duration(idx.Slot) * idx.SlotDuration) //nolint:gosec // slots fit in int64
		ch <- prometheus.MustNewConstMetric(c.age, prometheus.GaugeValue, c.now().Sub(slotStart).Seconds())
	}
}
