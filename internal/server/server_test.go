package server

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Gabrielfr-bld/reviewbot/internal/github"
	"github.com/Gabrielfr-bld/reviewbot/internal/llm"
	"github.com/Gabrielfr-bld/reviewbot/internal/metrics"
	"github.com/Gabrielfr-bld/reviewbot/internal/review"
)

var secret = []byte("topsecret")

// countingPlatform records how many reviews reached the platform.
type countingPlatform struct {
	review.Platform
	job  Job
	runs *atomic.Int32
}

func (c countingPlatform) PullRequest(context.Context) (review.PullRequest, error) {
	c.runs.Add(1)
	return review.PullRequest{Number: c.job.Number, BaseSHA: "b", HeadSHA: "h"}, nil
}

func (c countingPlatform) Existing(context.Context) (review.Existing, error) {
	// Pretend the head was already reviewed so the runner stops here.
	return review.Existing{SummaryBody: review.EncodeState(review.State{SHA: "h"})}, nil
}

func newTestServer(t *testing.T, queueSize int) (*Server, *atomic.Int32, *sync.WaitGroup) {
	t.Helper()
	var runs atomic.Int32
	var done sync.WaitGroup
	s := &Server{
		Secret:    secret,
		Runner:    &review.Runner{Engine: &review.Engine{Provider: &llm.Mock{}}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))},
		Metrics:   metrics.New(),
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Workers:   1,
		QueueSize: queueSize,
		Platform: func(j Job) review.Platform {
			defer done.Done()
			return countingPlatform{job: j, runs: &runs}
		},
	}
	return s, &runs, &done
}

const prPayload = `{"action":"opened","number":3,
	"pull_request":{"title":"t","body":"","draft":false,"state":"open","head":{"sha":"h"},"base":{"sha":"b"}},
	"repository":{"full_name":"octo/app"},"installation":{"id":9}}`

func deliver(h http.Handler, event, delivery, payload string, sign bool) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/webhook", strings.NewReader(payload))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", delivery)
	if sign {
		req.Header.Set("X-Hub-Signature-256", github.Sign(secret, []byte(payload)))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestWebhookRouting(t *testing.T) {
	s, runs, done := newTestServer(t, 10)
	s.Start()
	h := s.Handler()

	tests := []struct {
		name, event, delivery, payload string
		sign                           bool
		wantStatus                     int
	}{
		{"unsigned", "pull_request", "d0", prPayload, false, http.StatusUnauthorized},
		{"ping", "ping", "d1", `{"zen":"hi"}`, true, http.StatusOK},
		{"other event", "issues", "d2", `{}`, true, http.StatusNoContent},
		{"bad payload", "pull_request", "d3", `{"action":"opened"}`, true, http.StatusBadRequest},
		{"closed PR", "pull_request", "d4", strings.Replace(prPayload, `"opened"`, `"closed"`, 1), true, http.StatusNoContent},
		{"opened PR", "pull_request", "d5", prPayload, true, http.StatusAccepted},
		{"redelivery", "pull_request", "d5", prPayload, true, http.StatusAccepted},
	}
	done.Add(1) // only one job should reach a worker
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if rec := deliver(h, tt.event, tt.delivery, tt.payload, tt.sign); rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d (%s)", rec.Code, tt.wantStatus, rec.Body.String())
			}
		})
	}
	done.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if runs.Load() != 1 {
		t.Errorf("reviews run = %d, want 1", runs.Load())
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/metrics", nil))
	for _, want := range []string{
		`reviewbot_webhook_events_total{event="pull_request",result="bad_signature"} 1`,
		`reviewbot_webhook_events_total{event="pull_request",result="duplicate"} 1`,
		`reviewbot_reviews_total{outcome="skipped"} 1`,
	} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("metrics lack %s", want)
		}
	}
}

func TestWebhookQueueFull(t *testing.T) {
	s, _, _ := newTestServer(t, 1)
	// Do not start workers: build the queue by hand so it stays full.
	s.queue = make(chan Job, 1)
	s.seen = newRecentSet(10)
	h := s.Handler()
	if rec := deliver(h, "pull_request", "a", prPayload, true); rec.Code != http.StatusAccepted {
		t.Fatalf("first = %d", rec.Code)
	}
	if rec := deliver(h, "pull_request", "b", prPayload, true); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("second = %d, want 503", rec.Code)
	}
}

func TestPayloadTooLarge(t *testing.T) {
	s, _, _ := newTestServer(t, 1)
	s.Start()
	defer func() { _ = s.Stop(context.Background()) }()
	big := bytes.Repeat([]byte("x"), maxPayload+1)
	if rec := deliver(s.Handler(), "pull_request", "big", string(big), true); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d", rec.Code)
	}
}

func TestRecentSet(t *testing.T) {
	r := newRecentSet(2)
	if !r.add("a") || !r.add("b") || r.add("a") {
		t.Fatal("basic add failed")
	}
	r.add("c") // evicts "a"
	if !r.add("a") {
		t.Error("evicted key should be accepted again")
	}
}

func TestSameKeySerialised(t *testing.T) {
	s, _, _ := newTestServer(t, 1)
	s.locks = map[string]*sync.Mutex{}
	a := s.lockFor("octo/app#1")
	if a != s.lockFor("octo/app#1") || a == s.lockFor("octo/app#2") {
		t.Error("locks must be per PR")
	}
}
