package metrics

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
	"github.com/Gabrielfr-bld/reviewbot/internal/llm"
	"github.com/Gabrielfr-bld/reviewbot/internal/review"
)

func TestObserver(t *testing.T) {
	m := New()
	usage := llm.Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 400, Calls: 1}
	m.ChunkReviewed(review.ChunkStats{Provider: "anthropic", Model: "claude-opus-5-5", Usage: usage, CostUSD: 0.01, Repairs: 1, Duration: time.Second})
	m.ChunkReviewed(review.ChunkStats{Provider: "anthropic", Model: "claude-opus-5-5", Err: &llm.Error{Kind: llm.RateLimited, Err: errors.New("429")}})
	m.OnRetry("anthropic", 1, &llm.Error{Kind: llm.Transient, Err: errors.New("529")}, time.Second)
	m.Reviewed(&review.Result{
		ChunksTotal: 2, ChunksFailed: 1, CostUSD: 0.01, Usage: usage,
		Findings: []finding.Finding{{Severity: finding.High, Category: finding.Security}},
	}, 3*time.Second)
	m.Skipped()

	checks := []struct {
		name      string
		got, want float64
	}{
		{"cache_read tokens", testutil.ToFloat64(m.tokens.WithLabelValues("anthropic", "claude-opus-5-5", "cache_read")), 400},
		{"cost", testutil.ToFloat64(m.costUSD.WithLabelValues("anthropic", "claude-opus-5-5")), 0.01},
		{"error chunks", testutil.ToFloat64(m.chunks.WithLabelValues("anthropic", "claude-opus-5-5", "error")), 1},
		{"ok chunks", testutil.ToFloat64(m.chunks.WithLabelValues("anthropic", "claude-opus-5-5", "ok")), 1},
		{"provider errors", testutil.ToFloat64(m.providerErrs.WithLabelValues("anthropic", "rate_limited")), 1},
		{"retries", testutil.ToFloat64(m.retries.WithLabelValues("anthropic", "transient")), 1},
		{"repairs", testutil.ToFloat64(m.repairs.WithLabelValues("anthropic", "claude-opus-5-5")), 1},
		{"partial reviews", testutil.ToFloat64(m.reviews.WithLabelValues("partial")), 1},
		{"skipped reviews", testutil.ToFloat64(m.reviews.WithLabelValues("skipped")), 1},
		{"findings", testutil.ToFloat64(m.findings.WithLabelValues("high", "security")), 1},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), "GET", "/metrics", nil))
	body, _ := io.ReadAll(rec.Body)
	for _, name := range []string{"reviewbot_review_cost_usd_bucket", "reviewbot_llm_chunk_duration_seconds", "go_goroutines"} {
		if !strings.Contains(string(body), name) {
			t.Errorf("/metrics lacks %s", name)
		}
	}
}
