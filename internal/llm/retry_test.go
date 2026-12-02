package llm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
)

func rateLimited(after time.Duration) error {
	return &Error{Provider: "mock", Kind: RateLimited, StatusCode: 429, RetryAfter: after, Err: errors.New("429")}
}

func TestWithRetry(t *testing.T) {
	transient := &Error{Provider: "mock", Kind: Transient, StatusCode: 529, Err: errors.New("overloaded")}
	permanent := &Error{Provider: "mock", Kind: Permanent, StatusCode: 400, Err: errors.New("bad request")}
	refused := &Error{Provider: "mock", Kind: Refused, Err: errors.New("refusal")}

	tests := []struct {
		name      string
		script    []MockResponse
		attempts  int
		wantCalls int
		wantErr   error
		wantWaits []time.Duration // exact waits; nil means "don't check"
	}{
		{"success first try", []MockResponse{{Text: "ok"}}, 3, 1, nil, []time.Duration{}},
		{"retries rate limit honouring retry-after", []MockResponse{{Err: rateLimited(7 * time.Second)}, {Text: "ok"}}, 3, 2, nil, []time.Duration{7 * time.Second}},
		{"retries transient errors", []MockResponse{{Err: transient}, {Err: transient}, {Text: "ok"}}, 3, 3, nil, nil},
		{"gives up after max attempts", []MockResponse{{Err: transient}, {Err: transient}, {Err: transient}}, 3, 3, transient, nil},
		{"permanent error not retried", []MockResponse{{Err: permanent}}, 3, 1, permanent, []time.Duration{}},
		{"refusal not retried", []MockResponse{{Err: refused}}, 3, 1, refused, []time.Duration{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Mock{Responses: tt.script}
			var waits []time.Duration
			var observed int
			p := WithRetry(m, RetryPolicy{
				MaxAttempts: tt.attempts, BaseDelay: time.Second, MaxDelay: 10 * time.Second,
				OnRetry: func(string, int, error, time.Duration) { observed++ },
			}).(*retrying)
			p.sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }

			resp, err := p.Complete(context.Background(), Request{})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if err == nil && resp.Text != "ok" {
				t.Errorf("text = %q", resp.Text)
			}
			if got := len(m.Calls()); got != tt.wantCalls {
				t.Errorf("calls = %d, want %d", got, tt.wantCalls)
			}
			if observed != len(waits) {
				t.Errorf("OnRetry called %d times for %d waits", observed, len(waits))
			}
			if tt.wantWaits != nil && len(waits) != len(tt.wantWaits) {
				t.Fatalf("waits = %v, want %v", waits, tt.wantWaits)
			}
			for i, w := range tt.wantWaits {
				if waits[i] != w {
					t.Errorf("wait[%d] = %v, want %v", i, waits[i], w)
				}
			}
		})
	}
}

func TestBackoffBounds(t *testing.T) {
	r := &retrying{pol: RetryPolicy{BaseDelay: time.Second, MaxDelay: 5 * time.Second}}
	for attempt := 1; attempt <= 10; attempt++ {
		for range 50 {
			ceiling := min(time.Second<<(attempt-1), 5*time.Second)
			if d := r.backoff(attempt, errors.New("x")); d < 0 || d > ceiling {
				t.Fatalf("attempt %d: backoff %v outside [0, %v]", attempt, d, ceiling)
			}
		}
	}
	if d := r.backoff(1, rateLimited(time.Hour)); d != 10*time.Second {
		t.Errorf("huge Retry-After should be capped at 2*MaxDelay, got %v", d)
	}
}

func TestWithRetryStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	m := &Mock{Func: func(context.Context, Request) (Response, error) { return Response{}, rateLimited(0) }}
	p := WithRetry(m, RetryPolicy{MaxAttempts: 100, BaseDelay: time.Hour, MaxDelay: time.Hour})
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()

	start := time.Now()
	_, err := p.Complete(ctx, Request{})
	if KindOf(err) != RateLimited {
		t.Fatalf("err = %v, want the last provider error", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("retry loop ignored context cancellation")
	}
}

const validAnswer = `{"summary":"ok","findings":[{"file":"a.go","line":2,"severity":"high","category":"bug","message":"m","suggestion":"","rule_id":""}]}`

func TestGenerate(t *testing.T) {
	onlyLine2 := func(f finding.Finding) error {
		if f.Line != 2 {
			return errors.New("line is not part of the diff")
		}
		return nil
	}
	badLine := `{"summary":"ok","findings":[{"file":"a.go","line":99,"severity":"high","category":"bug","message":"m","suggestion":"","rule_id":""}]}`
	mixed := `{"summary":"ok","findings":[
		{"file":"a.go","line":2,"severity":"high","category":"bug","message":"m","suggestion":"","rule_id":""},
		{"file":"a.go","line":99,"severity":"high","category":"bug","message":"m","suggestion":"","rule_id":""}]}`
	u := Usage{InputTokens: 100, OutputTokens: 10}

	tests := []struct {
		name         string
		script       []MockResponse
		maxRepairs   int
		wantRepairs  int
		wantFindings int
		wantInvalid  bool
		wantCalls    int
	}{
		{"valid first time", []MockResponse{{Text: validAnswer, Usage: u}}, 2, 0, 1, false, 1},
		{"repairs invalid json", []MockResponse{{Text: "oops", Usage: u}, {Text: validAnswer, Usage: u}}, 2, 1, 1, false, 2},
		{"repairs bad line", []MockResponse{{Text: badLine, Usage: u}, {Text: validAnswer, Usage: u}}, 2, 1, 1, false, 2},
		{"keeps best partial result when repairs run out", []MockResponse{{Text: mixed, Usage: u}, {Text: badLine, Usage: u}}, 1, 1, 1, true, 2},
		{"no repairs allowed", []MockResponse{{Text: "oops", Usage: u}}, 0, 0, 0, true, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Mock{Responses: tt.script}
			gen, err := Generate(context.Background(), m, Request{Model: "x", Prompt: "diff"}, onlyLine2, tt.maxRepairs)
			if err != nil {
				t.Fatal(err)
			}
			if gen.Repairs != tt.wantRepairs || len(gen.Result.Findings) != tt.wantFindings || (gen.Invalid != nil) != tt.wantInvalid {
				t.Errorf("gen = repairs %d, findings %d, invalid %v", gen.Repairs, len(gen.Result.Findings), gen.Invalid)
			}
			calls := m.Calls()
			if len(calls) != tt.wantCalls {
				t.Fatalf("calls = %d, want %d", len(calls), tt.wantCalls)
			}
			if gen.Usage.Calls != tt.wantCalls || gen.Usage.InputTokens != 100*tt.wantCalls {
				t.Errorf("usage not accumulated: %+v", gen.Usage)
			}
			// Each repair call replays the previous answer and the feedback.
			for i, c := range calls {
				if len(c.Repairs) != i {
					t.Errorf("call %d has %d repair turns, want %d", i, len(c.Repairs), i)
				}
			}
			if len(calls) > 1 && !strings.Contains(calls[1].Repairs[0].User, "problems") {
				t.Errorf("repair prompt = %q", calls[1].Repairs[0].User)
			}
		})
	}
}

func TestGenerateTruncated(t *testing.T) {
	m := &Mock{Func: func(_ context.Context, req Request) (Response, error) {
		return Response{Text: validAnswer, Truncated: len(req.Repairs) == 0, Usage: Usage{Calls: 1}}, nil
	}}
	gen, err := Generate(context.Background(), m, Request{}, nil, 1)
	if err != nil || gen.Repairs != 1 || gen.Invalid != nil {
		t.Fatalf("gen = %+v, err = %v", gen, err)
	}
}

func TestGenerateProviderError(t *testing.T) {
	m := &Mock{Responses: []MockResponse{{Err: rateLimited(0)}}}
	if _, err := Generate(context.Background(), m, Request{}, nil, 2); KindOf(err) != RateLimited {
		t.Fatalf("err = %v", err)
	}
}
