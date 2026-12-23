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

	forwarder atomic.Pointer[forward.Answerer]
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
		&state{sources: sources, forwarder: &m.forwarder},
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	sources.Events.Consume(consumerName, isCounted, m.count)
	return m
}

// Forwarding adds the state of the cache and the upstreams, which there is only
// once the node has loaded its settings.
func (m *Metrics) Forwarding(forwarder *forward.Answerer) { m.forwarder.Store(forwarder) }

func isCounted(e events.Event) bool {
	switch e.(type) {
	case wire.Answered, forward.Asked, audit.Entry:
		return true
	default:
		return false
	}
}

func (m *Metrics) count(e events.Event) {
	switch e := e.(type) {
	case wire.Answered:
		m.queries.WithLabelValues(e.Code.String(), string(e.Reason)).Inc()
		m.queryDuration.WithLabelValues(string(e.Reason)).Observe(e.Took.Seconds())
	case forward.Asked:
		m.upstreamQueries.WithLabelValues(e.Server.String(), string(e.Outcome)).Inc()
		m.upstreamDuration.WithLabelValues(e.Server.String()).Observe(e.Took.Seconds())
	case audit.Entry:
		result := "applied"
		if e.Refused != nil {
			result = "refused"
		}
		m.changes.WithLabelValues(string(e.Object.Kind), string(e.Route), result).Inc()
	}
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
