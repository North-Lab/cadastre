// Package metrics serves what Prometheus collects from a node. A label never has
// a client's address or a name that a client asked for: those have no limit, and
// tell who looks at what.
package metrics

import (
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/forward"
	"github.com/North-Lab/cadastre/internal/wire"
)

const (
	consumerName  = "metrics"
	maxScrapes    = 4
	scrapeTimeout = 10 * time.Second
)

// durations reach from an answer out of memory to the longest wait for upstreams.
var durations = []float64{.0001, .00025, .0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5}

type Metrics struct {
	registry *prometheus.Registry

	queries          *prometheus.CounterVec
	queryDuration    *prometheus.HistogramVec
	upstreamQueries  *prometheus.CounterVec
	upstreamDuration *prometheus.HistogramVec
	changes          *prometheus.CounterVec

	answerer atomic.Pointer[forward.Answerer]
}

// New counts the events of the stream from now on.
func New(sources Sources) *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		queries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cadastre_queries_total", Help: "DNS queries by the code of their answer and how it came about.",
		}, []string{"result", "reason"}),
		queryDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "cadastre_query_duration_seconds", Help: "Time from receiving a DNS query until its answer was ready.", Buckets: durations,
		}, []string{"reason"}),
		upstreamQueries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cadastre_upstream_queries_total", Help: "Questions to upstreams by what came of them, without checks.",
		}, []string{"upstream", "outcome"}),
		upstreamDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "cadastre_upstream_query_duration_seconds", Help: "Time that questions to upstreams took, whatever came of them.", Buckets: durations,
		}, []string{"upstream"}),
		changes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cadastre_changes_total", Help: "Entries that the audit history got while this node ran, by the kind of object, the route and whether the change was applied or refused.",
		}, []string{"object", "route", "result"}),
	}
	m.registry.MustRegister(
		m.queries, m.queryDuration, m.upstreamQueries, m.upstreamDuration, m.changes,
		&state{sources: sources, answerer: &m.answerer},
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	isCounted := func(e events.Event) bool { return countingOf(e) != nil }
	sources.Events.Consume(consumerName, isCounted, func(e events.Event) { countingOf(e)(m, e) })
	return m
}

// Forwarding adds the state of the cache and the upstreams, which there is only
// once the node has loaded its settings.
func (m *Metrics) Forwarding(answerer *forward.Answerer) { m.answerer.Store(answerer) }

// countingOf returns how an event is counted, or nil for one that is not.
func countingOf(e events.Event) func(*Metrics, events.Event) {
	switch e.(type) {
	case wire.Answered:
		return (*Metrics).countQuery
	case forward.Asked:
		return (*Metrics).countUpstreamQuery
	case audit.Entry:
		return (*Metrics).countChange
	default:
		return nil
	}
}

func (m *Metrics) countQuery(e events.Event) {
	answered := e.(wire.Answered)
	m.queries.WithLabelValues(answered.Code.String(), string(answered.Reason)).Inc()
	m.queryDuration.WithLabelValues(string(answered.Reason)).Observe(answered.Took.Seconds())
}

func (m *Metrics) countUpstreamQuery(e events.Event) {
	asked := e.(forward.Asked)
	m.upstreamQueries.WithLabelValues(asked.Upstream, string(asked.Outcome)).Inc()
	m.upstreamDuration.WithLabelValues(asked.Upstream).Observe(asked.Took.Seconds())
}

func (m *Metrics) countChange(e events.Event) {
	entry := e.(audit.Entry)
	result := "applied"
	if entry.Refused != nil {
		result = "refused"
	}
	m.changes.WithLabelValues(string(entry.Object.Kind), string(entry.Route), result).Inc()
}

// Handler serves the metrics at /metrics.
func (m *Metrics) Handler(log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelError), ErrorHandling: promhttp.ContinueOnError,
		MaxRequestsInFlight: maxScrapes, Timeout: scrapeTimeout,
	}))
	return mux
}
