package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type capturedRequest struct {
	Header http.Header
	Body   map[string]any
}

// fakeAnthropic serves canned Messages API responses and records requests.
func fakeAnthropic(t *testing.T, status int, headers map[string]string, body string) (*Anthropic, *[]capturedRequest) {
	t.Helper()
	var reqs []capturedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		reqs = append(reqs, capturedRequest{Header: r.Header.Clone(), Body: decoded})
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return NewAnthropic(AnthropicOptions{APIKey: "test-key", BaseURL: srv.URL}), &reqs
}

func messageJSON(stopReason, text string) string {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-opus-5-5",
		"stop_reason":  stopReason,
		"stop_details": map[string]any{"type": "refusal", "category": "cyber", "explanation": "declined"},
		"content": []any{
			map[string]any{"type": "thinking", "thinking": "", "signature": "sig"},
			map[string]any{"type": "text", "text": text},
		},
		"usage": map[string]any{
			"input_tokens": 1200, "output_tokens": 300,
			"cache_read_input_tokens": 4000, "cache_creation_input_tokens": 0,
		},
	})
	return string(b)
}

func TestAnthropicComplete(t *testing.T) {
	p, reqs := fakeAnthropic(t, 200, nil, messageJSON("end_turn", validAnswer))
	resp, err := p.Complete(context.Background(), Request{
		Model: "claude-opus-5-5", Effort: "medium", System: "be a reviewer", Prompt: "### a.go",
		Schema:  ResultSchema(),
		Repairs: []Turn{{Assistant: "bad", User: "fix it"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != validAnswer || resp.Model != "claude-opus-5-5" || resp.Truncated {
		t.Errorf("resp = %+v", resp)
	}
	want := Usage{InputTokens: 1200, OutputTokens: 300, CacheReadTokens: 4000, Calls: 1}
	if resp.Usage != want {
		t.Errorf("usage = %+v, want %+v", resp.Usage, want)
	}

	if len(*reqs) != 1 {
		t.Fatalf("requests = %d", len(*reqs))
	}
	got := (*reqs)[0]
	if !strings.Contains(got.Header.Get("Anthropic-Beta"), "server-side-fallback-2026-07-01") {
		t.Errorf("beta header = %q", got.Header.Get("Anthropic-Beta"))
	}
	body := got.Body
	if body["fallbacks"] != "default" {
		t.Errorf("fallbacks = %v", body["fallbacks"])
	}
	oc, _ := body["output_config"].(map[string]any)
	format, _ := oc["format"].(map[string]any)
	if oc["effort"] != "medium" || format["type"] != "json_schema" || format["schema"] == nil {
		t.Errorf("output_config = %v", oc)
	}
	system, _ := body["system"].([]any)
	if len(system) != 1 || system[0].(map[string]any)["cache_control"] == nil {
		t.Errorf("system prompt not cached: %v", body["system"])
	}
	msgs, _ := body["messages"].([]any)
	roles := []string{}
	for _, m := range msgs {
		roles = append(roles, m.(map[string]any)["role"].(string))
	}
	if strings.Join(roles, ",") != "user,assistant,user" {
		t.Errorf("message roles = %v", roles)
	}
}

func TestAnthropicStopReasons(t *testing.T) {
	p, _ := fakeAnthropic(t, 200, nil, messageJSON("max_tokens", "{"))
	resp, err := p.Complete(context.Background(), Request{Model: "m"})
	if err != nil || !resp.Truncated {
		t.Errorf("max_tokens: resp = %+v, err = %v", resp, err)
	}

	p, _ = fakeAnthropic(t, 200, nil, messageJSON("refusal", ""))
	if _, err := p.Complete(context.Background(), Request{Model: "m"}); KindOf(err) != Refused || !strings.Contains(err.Error(), "cyber") {
		t.Errorf("refusal: err = %v", err)
	}
}

func TestAnthropicErrors(t *testing.T) {
	errBody := `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`
	tests := []struct {
		status    int
		headers   map[string]string
		wantKind  ErrorKind
		wantAfter time.Duration
	}{
		{429, map[string]string{"Retry-After": "12"}, RateLimited, 12 * time.Second},
		{529, nil, Transient, 0},
		{500, nil, Transient, 0},
		{408, nil, Transient, 0},
		{400, nil, Permanent, 0},
		{401, nil, Permanent, 0},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			p, _ := fakeAnthropic(t, tt.status, tt.headers, errBody)
			_, err := p.Complete(context.Background(), Request{Model: "m"})
			var e *Error
			if !asError(err, &e) {
				t.Fatalf("err = %T %v, want *Error", err, err)
			}
			if e.Kind != tt.wantKind || e.StatusCode != tt.status || e.RetryAfter != tt.wantAfter {
				t.Errorf("got kind %v status %d after %v", e.Kind, e.StatusCode, e.RetryAfter)
			}
		})
	}

	// Connection failures are transient.
	p := NewAnthropic(AnthropicOptions{APIKey: "k", BaseURL: "http://127.0.0.1:1"})
	if _, err := p.Complete(context.Background(), Request{Model: "m"}); KindOf(err) != Transient {
		t.Errorf("connection error kind = %v (%v)", KindOf(err), err)
	}
}

func TestDisableFallbacks(t *testing.T) {
	srvReqs := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srvReqs++
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "fallbacks") {
			t.Errorf("fallbacks sent although disabled: %s", raw)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, messageJSON("end_turn", validAnswer))
	}))
	defer srv.Close()
	p := NewAnthropic(AnthropicOptions{APIKey: "k", BaseURL: srv.URL, DisableFallbacks: true})
	if _, err := p.Complete(context.Background(), Request{Model: "m"}); err != nil || srvReqs != 1 {
		t.Fatalf("err = %v, requests = %d", err, srvReqs)
	}
}

func TestParseRetryAfter(t *testing.T) {
	if d := parseRetryAfter("1.5"); d != 1500*time.Millisecond {
		t.Errorf("seconds: %v", d)
	}
	if d := parseRetryAfter(time.Now().Add(time.Minute).UTC().Format(http.TimeFormat)); d <= 0 || d > time.Minute {
		t.Errorf("http date: %v", d)
	}
	if d := parseRetryAfter("soon"); d != 0 {
		t.Errorf("garbage: %v", d)
	}
}

func asError(err error, target **Error) bool {
	e, ok := err.(*Error) //nolint:errorlint // the provider returns *Error unwrapped
	if ok {
		*target = e
	}
	return ok
}
