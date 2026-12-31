package cells

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// SleeperMeasures counts what a Sleeper does. nil counts nothing.
type SleeperMeasures struct {
	slept, wakesFailed prometheus.Counter
	roundsFailed       prometheus.Counter
	lastRound          prometheus.Gauge
	wakes              prometheus.Histogram
}

// NewSleeperMeasures registers them on r.
func NewSleeperMeasures(r prometheus.Registerer) *SleeperMeasures {
	m := &SleeperMeasures{
		slept: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tenant_manager_tenants_slept_total",
			Help: "Tenants that went to sleep.",
		}),
		roundsFailed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tenant_manager_sleep_rounds_failed_total",
			Help: "Hourly rounds in which a tenant should have gone to sleep and did not.",
		}),
		lastRound: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tenant_manager_sleep_round_timestamp_seconds",
			Help: "When the last round over all tenants ended. There is one each hour.",
		}),
		wakesFailed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tenant_manager_wakes_failed_total",
			Help: "Tenants that somebody asked for and that did not wake up.",
		}),
		// A request waits 20 seconds at most.
		wakes: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "tenant_manager_wake_duration_seconds",
			Help:    "How long a tenant took to wake up.",
			Buckets: []float64{0.5, 1, 2, 5, 10, 20, 60},
		}),
	}
	r.MustRegister(m.slept, m.roundsFailed, m.lastRound, m.wakesFailed, m.wakes)
	return m
}

func (m *SleeperMeasures) rounds(slept int, err error, stopped bool) {
	if m == nil {
		return
	}
	m.slept.Add(float64(slept))
	if stopped {
		return
	}
	if err != nil {
		m.roundsFailed.Inc()
	}
	m.lastRound.SetToCurrentTime()
}

func (m *SleeperMeasures) woke(took time.Duration) {
	if m != nil {
		m.wakes.Observe(took.Seconds())
	}
}

func (m *SleeperMeasures) wakeFailed() {
	if m != nil {
		m.wakesFailed.Inc()
	}
}
