// Package server is the GitHub App: it receives webhooks, verifies them and
// queues reviews for a pool of workers.
package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Gabrielfr-bld/reviewbot/internal/github"
	"github.com/Gabrielfr-bld/reviewbot/internal/metrics"
	"github.com/Gabrielfr-bld/reviewbot/internal/review"
)

// Job is one review to run.
type Job struct {
	DeliveryID     string
	InstallationID int64
	Owner, Repo    string
	Number         int
}

func (j Job) key() string { return fmt.Sprintf("%s/%s#%d", j.Owner, j.Repo, j.Number) }

// PlatformFactory builds the review.Platform for a job; injectable for tests.
type PlatformFactory func(Job) review.Platform

// Server handles webhooks and runs reviews in the background.
//
// The webhook answers 202 right away and the review runs on a bounded queue:
// GitHub gives up on deliveries after 10 seconds, and a review can take
// minutes. The trade-off is that queued jobs are lost if the process stops;
// GitHub's "redeliver" button or the next push recovers them, and a durable
// queue (Redis, SQS) is the next step for higher volumes.
type Server struct {
	Secret        []byte
	Runner        *review.Runner
	Platform      PlatformFactory
	Metrics       *metrics.Metrics
	Logger        *slog.Logger
	Workers       int
	QueueSize     int
	ReviewTimeout time.Duration

	queue chan Job
	wg    sync.WaitGroup

	locksMu sync.Mutex
	locks   map[string]*sync.Mutex

	seen *recentSet
}

// Start launches the workers. Call Stop to drain them.
func (s *Server) Start() {
	if s.Workers < 1 {
		s.Workers = 2
	}
	if s.QueueSize < 1 {
		s.QueueSize = 100
	}
	if s.ReviewTimeout <= 0 {
		s.ReviewTimeout = 10 * time.Minute
	}
	s.queue = make(chan Job, s.QueueSize)
	s.locks = map[string]*sync.Mutex{}
	s.seen = newRecentSet(1000)
	for range s.Workers {
		s.wg.Go(s.worker)
	}
}

// Stop stops accepting jobs and waits for running ones, up to ctx.
func (s *Server) Stop(ctx context.Context) error {
	close(s.queue)
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("workers still running: %w", ctx.Err())
	}
}

// Handler returns the HTTP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhook", s.handleWebhook)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	if s.Metrics != nil {
		mux.Handle("GET /metrics", s.Metrics.Handler())
	}
	return mux
}

const maxPayload = 25 << 20 // GitHub caps payloads at 25 MB

func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	event := r.Header.Get("X-GitHub-Event")
	delivery := r.Header.Get("X-GitHub-Delivery")
	log := s.Logger.With("event", event, "delivery", delivery)

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPayload))
	if err != nil {
		s.count(event, "too_large")
		http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
		return
	}
	// Verify before parsing anything: unauthenticated input never reaches
	// the JSON decoder.
	if err := github.VerifySignature(s.Secret, body, r.Header.Get("X-Hub-Signature-256")); err != nil {
		s.count(event, "bad_signature")
		log.WarnContext(r.Context(), "rejected webhook", "err", err, "remote", r.RemoteAddr)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	switch event {
	case "ping":
		s.count(event, "ok")
		_, _ = io.WriteString(w, "pong\n")
		return
	case "pull_request":
	default:
		s.count(event, "ignored")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	ev, err := github.ParsePullRequestEvent(body)
	if err != nil {
		s.count(event, "bad_payload")
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !ev.ShouldReview() {
		s.count(event, "ignored")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// GitHub retries deliveries; the same ID must not queue twice.
	if delivery != "" && !s.seen.add(delivery) {
		s.count(event, "duplicate")
		w.WriteHeader(http.StatusAccepted)
		return
	}

	owner, repo := ev.Repo()
	job := Job{DeliveryID: delivery, InstallationID: ev.Installation.ID, Owner: owner, Repo: repo, Number: ev.Number}
	select {
	case s.queue <- job:
		s.count(event, "queued")
		if s.Metrics != nil {
			s.Metrics.QueueDepth.Set(float64(len(s.queue)))
		}
		log.InfoContext(r.Context(), "review queued", "pr", job.key(), "action", ev.Action)
		w.WriteHeader(http.StatusAccepted)
	default:
		s.count(event, "queue_full")
		log.ErrorContext(r.Context(), "queue full, dropping review", "pr", job.key())
		http.Error(w, "busy, retry later", http.StatusServiceUnavailable)
	}
}

func (s *Server) worker() {
	for job := range s.queue {
		if s.Metrics != nil {
			s.Metrics.QueueDepth.Set(float64(len(s.queue)))
		}
		s.run(job)
	}
}

// run reviews one PR. Jobs for the same PR are serialised: a push that
// arrives while its PR is being reviewed waits, then the runner sees the new
// head and reviews only the new commits.
func (s *Server) run(job Job) {
	lock := s.lockFor(job.key())
	lock.Lock()
	defer lock.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), s.ReviewTimeout)
	defer cancel()
	log := s.Logger.With("pr", job.key(), "delivery", job.DeliveryID)

	defer func() {
		if r := recover(); r != nil {
			log.ErrorContext(ctx, "review panicked", "panic", r)
		}
	}()

	out, err := s.Runner.Run(ctx, s.Platform(job))
	switch {
	case err != nil:
		level := slog.LevelError
		if errors.Is(err, context.Canceled) {
			level = slog.LevelWarn
		}
		log.Log(ctx, level, "review failed", "err", err)
	case out.Skipped:
		if s.Metrics != nil {
			s.Metrics.Skipped()
		}
		log.InfoContext(ctx, "review skipped", "reason", out.Reason)
	default:
		log.InfoContext(ctx, "review published", "findings", len(out.Result.Findings),
			"incremental", out.Incremental, "risk", out.Result.RiskScore, "cost_usd", out.Result.CostUSD)
	}
}

func (s *Server) lockFor(key string) *sync.Mutex {
	s.locksMu.Lock()
	defer s.locksMu.Unlock()
	l, ok := s.locks[key]
	if !ok {
		l = &sync.Mutex{}
		s.locks[key] = l
	}
	return l
}

func (s *Server) count(event, result string) {
	if s.Metrics != nil {
		s.Metrics.Webhooks.WithLabelValues(cmpOr(event, "unknown"), result).Inc()
	}
}

// recentSet remembers the last n keys (bounded memory).
type recentSet struct {
	mu   sync.Mutex
	keys map[string]bool
	ring []string
	next int
}

func newRecentSet(n int) *recentSet {
	return &recentSet{keys: make(map[string]bool, n), ring: make([]string, n)}
}

// add returns false if key was already present.
func (r *recentSet) add(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.keys[key] {
		return false
	}
	if old := r.ring[r.next]; old != "" {
		delete(r.keys, old)
	}
	r.ring[r.next] = key
	r.keys[key] = true
	r.next = (r.next + 1) % len(r.ring)
	return true
}

func cmpOr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
