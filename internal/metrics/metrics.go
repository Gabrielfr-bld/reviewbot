// Package metrics exposes Prometheus metrics for reviews and LLM calls. It
// implements review.Observer, so the core only depends on an interface.
package metrics

import (
	"errors"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Gabrielfr-bld/reviewbot/internal/llm"
	"github.com/Gabrielfr-bld/reviewbot/internal/review"
)

const ns = "reviewbot"

// Metrics holds every collector. Create it with New.
type Metrics struct {
	reg *prometheus.Registry

	tokens        *prometheus.CounterVec
	costUSD       *prometheus.CounterVec
	chunks        *prometheus.CounterVec
	providerErrs  *prometheus.CounterVec
	retries       *prometheus.CounterVec
	repairs       *prometheus.CounterVec
	chunkDuration *prometheus.HistogramVec

	reviews        *prometheus.CounterVec
	reviewDuration prometheus.Histogram
	reviewCost     prometheus.Histogram
	reviewTokens   prometheus.Histogram
	findings       *prometheus.CounterVec

	// Webhook server.
	Webhooks   *prometheus.CounterVec
	QueueDepth prometheus.Gauge
}

// New registers the collectors on a fresh registry (plus Go and process
// collectors) so tests can create as many instances as they like.
func New() *Metrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	f := factory{reg}
	return &Metrics{
		reg: reg,
		tokens: f.counterVec("llm_tokens_total", "Tokens used, by provider, model and type (input, output, cache_read, cache_write).",
			"provider", "model", "type"),
		costUSD: f.counterVec("llm_cost_usd_total", "Estimated LLM cost in USD.", "provider", "model"),
		chunks: f.counterVec("llm_chunks_total", "Diff chunks sent to the LLM, by outcome (ok, invalid, error).",
			"provider", "model", "outcome"),
		providerErrs: f.counterVec("llm_errors_total", "LLM errors after retries, by provider and kind.", "provider", "kind"),
		retries:      f.counterVec("llm_retries_total", "LLM calls retried after a rate limit or transient error.", "provider", "kind"),
		repairs:      f.counterVec("llm_repairs_total", "Extra LLM calls made to fix invalid answers.", "provider", "model"),
		chunkDuration: f.histogramVec("llm_chunk_duration_seconds", "Time to review one chunk, retries and repairs included.",
			prometheus.ExponentialBuckets(0.5, 2, 10), "provider"),

		reviews: f.counterVec("reviews_total", "Pull request reviews, by outcome (ok, partial, failed, skipped).", "outcome"),
		reviewDuration: f.histogram("review_duration_seconds", "Latency of a whole PR review.",
			prometheus.ExponentialBuckets(1, 2, 10)),
		reviewCost: f.histogram("review_cost_usd", "Estimated LLM cost of one PR review in USD.",
			[]float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5}),
		reviewTokens: f.histogram("review_tokens", "Input plus output tokens used by one PR review.",
			prometheus.ExponentialBuckets(1000, 2, 10)),
		findings: f.counterVec("findings_total", "Findings posted, by severity and category.", "severity", "category"),

		Webhooks:   f.counterVec("webhook_events_total", "Webhook deliveries, by event and result.", "event", "result"),
		QueueDepth: f.gauge("queue_depth", "Reviews waiting for a worker."),
	}
}

// Handler serves the /metrics endpoint.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{Registry: m.reg})
}

// Registry exposes the registry (for tests and extra collectors).
func (m *Metrics) Registry() *prometheus.Registry { return m.reg }

// ChunkReviewed implements review.Observer.
func (m *Metrics) ChunkReviewed(c review.ChunkStats) {
	m.tokens.WithLabelValues(c.Provider, c.Model, "input").Add(float64(c.Usage.InputTokens))
	m.tokens.WithLabelValues(c.Provider, c.Model, "output").Add(float64(c.Usage.OutputTokens))
	m.tokens.WithLabelValues(c.Provider, c.Model, "cache_read").Add(float64(c.Usage.CacheReadTokens))
	m.tokens.WithLabelValues(c.Provider, c.Model, "cache_write").Add(float64(c.Usage.CacheWriteTokens))
	m.costUSD.WithLabelValues(c.Provider, c.Model).Add(c.CostUSD)
	m.repairs.WithLabelValues(c.Provider, c.Model).Add(float64(c.Repairs))
	m.chunkDuration.WithLabelValues(c.Provider).Observe(c.Duration.Seconds())

	outcome := "ok"
	switch {
	case c.Err != nil:
		outcome = "error"
		m.providerErrs.WithLabelValues(c.Provider, errorKind(c.Err)).Inc()
	case c.Invalid:
		outcome = "invalid"
	}
	m.chunks.WithLabelValues(c.Provider, c.Model, outcome).Inc()
}

// Reviewed implements review.Observer.
func (m *Metrics) Reviewed(r *review.Result, took time.Duration) {
	outcome := "ok"
	switch {
	case r.ChunksTotal > 0 && r.ChunksFailed == r.ChunksTotal:
		outcome = "failed"
	case r.ChunksFailed > 0:
		outcome = "partial"
	}
	m.reviews.WithLabelValues(outcome).Inc()
	m.reviewDuration.Observe(took.Seconds())
	if r.ChunksTotal > 0 {
		m.reviewCost.Observe(r.CostUSD)
		m.reviewTokens.Observe(float64(r.Usage.InputTokens + r.Usage.CacheReadTokens + r.Usage.CacheWriteTokens + r.Usage.OutputTokens))
	}
	for _, f := range r.Findings {
		m.findings.WithLabelValues(string(f.Severity), string(f.Category)).Inc()
	}
}

// Skipped counts a review that was not needed (head already reviewed).
func (m *Metrics) Skipped() { m.reviews.WithLabelValues("skipped").Inc() }

// OnRetry is a llm.RetryPolicy hook.
func (m *Metrics) OnRetry(provider string, _ int, err error, _ time.Duration) {
	m.retries.WithLabelValues(provider, errorKind(err)).Inc()
}

func errorKind(err error) string {
	var e *llm.Error
	if errors.As(err, &e) {
		return e.Kind.String()
	}
	return "other"
}

type factory struct{ reg prometheus.Registerer }

func (f factory) counterVec(name, help string, labels ...string) *prometheus.CounterVec {
	c := prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: name, Help: help}, labels)
	f.reg.MustRegister(c)
	return c
}

func (f factory) histogramVec(name, help string, buckets []float64, labels ...string) *prometheus.HistogramVec {
	h := prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: ns, Name: name, Help: help, Buckets: buckets}, labels)
	f.reg.MustRegister(h)
	return h
}

func (f factory) histogram(name, help string, buckets []float64) prometheus.Histogram {
	h := prometheus.NewHistogram(prometheus.HistogramOpts{Namespace: ns, Name: name, Help: help, Buckets: buckets})
	f.reg.MustRegister(h)
	return h
}

func (f factory) gauge(name, help string) prometheus.Gauge {
	g := prometheus.NewGauge(prometheus.GaugeOpts{Namespace: ns, Name: name, Help: help})
	f.reg.MustRegister(g)
	return g
}
