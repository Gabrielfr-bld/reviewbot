package llm

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
)

func TestParseResult(t *testing.T) {
	onlyMainGo := func(f finding.Finding) error {
		if f.Path != "main.go" {
			return errors.New("file is not part of this diff")
		}
		return nil
	}
	tests := []struct {
		name         string
		text         string
		wantFindings int
		wantErr      string // substring; empty means no error
	}{
		{
			name:         "valid answer",
			text:         `{"summary":"s","findings":[{"file":"main.go","line":3,"severity":"high","category":"bug","message":"nil deref","suggestion":"","rule_id":""}]}`,
			wantFindings: 1,
		},
		{
			name:         "fenced and normalised case",
			text:         "Here you go:\n```json\n{\"summary\":\"s\",\"findings\":[{\"file\":\"main.go\",\"line\":3,\"severity\":\" HIGH \",\"category\":\"Security\",\"message\":\"x\",\"suggestion\":\"\",\"rule_id\":\"\"}]}\n```",
			wantFindings: 1,
		},
		{
			name:    "not json",
			text:    "I could not review this.",
			wantErr: "not valid JSON",
		},
		{
			name:    "unknown field",
			text:    `{"summary":"s","findings":[],"score":3}`,
			wantErr: "unknown field",
		},
		{
			name: "invalid findings are dropped and reported",
			text: `{"summary":"s","findings":[
				{"file":"main.go","line":3,"severity":"high","category":"bug","message":"ok","suggestion":"","rule_id":""},
				{"file":"main.go","line":0,"severity":"high","category":"bug","message":"bad line","suggestion":"","rule_id":""},
				{"file":"main.go","line":4,"severity":"urgent","category":"bug","message":"bad sev","suggestion":"","rule_id":""},
				{"file":"main.go","line":4,"severity":"low","category":"style","message":"bad cat","suggestion":"","rule_id":""},
				{"file":"main.go","line":4,"severity":"low","category":"bug","message":"  ","suggestion":"","rule_id":""},
				{"file":"other.go","line":4,"severity":"low","category":"bug","message":"wrong file","suggestion":"","rule_id":""}
			]}`,
			wantFindings: 1,
			wantErr:      "findings[5] (other.go:4): file is not part of this diff",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := ParseResult(tt.text, onlyMainGo)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
			}
			if len(res.Findings) != tt.wantFindings {
				t.Errorf("got %d valid findings, want %d: %+v", len(res.Findings), tt.wantFindings, res.Findings)
			}
			for _, f := range res.Findings {
				if !f.Severity.Valid() || !f.Category.Valid() {
					t.Errorf("finding not normalised: %+v", f)
				}
			}
		})
	}
}

func TestResultSchemaIsStrict(t *testing.T) {
	// Constrained decoding needs every object closed and fully required.
	var walk func(path string, v any)
	walk = func(path string, v any) {
		m, ok := v.(map[string]any)
		if !ok {
			return
		}
		if m["type"] == "object" {
			if m["additionalProperties"] != false {
				t.Errorf("%s: additionalProperties must be false", path)
			}
			props := m["properties"].(map[string]any)
			req := m["required"].([]any)
			if len(req) != len(props) {
				t.Errorf("%s: %d properties but %d required", path, len(props), len(req))
			}
			for k, p := range props {
				walk(path+"."+k, p)
			}
		}
		if items, ok := m["items"]; ok {
			walk(path+"[]", items)
		}
	}
	schema := ResultSchema()
	walk("$", schema)
	if _, err := json.Marshal(schema); err != nil {
		t.Fatal(err)
	}
}

func TestMock(t *testing.T) {
	m := &Mock{Responses: []MockResponse{
		{Text: "first", Usage: Usage{InputTokens: 10}},
		{Err: &Error{Provider: "mock", Kind: RateLimited, Err: errors.New("slow down")}},
	}}
	ctx := context.Background()
	r, err := m.Complete(ctx, Request{Model: "m", Prompt: "a"})
	if err != nil || r.Text != "first" || r.Usage.InputTokens != 10 || r.Usage.Calls != 1 {
		t.Fatalf("first call = %+v, %v", r, err)
	}
	if _, err := m.Complete(ctx, Request{}); KindOf(err) != RateLimited {
		t.Fatalf("second call error kind = %v", KindOf(err))
	}
	if r, _ := m.Complete(ctx, Request{}); !strings.Contains(r.Text, "findings") {
		t.Errorf("default answer = %q", r.Text)
	}

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { _, _ = m.Complete(ctx, Request{}) })
	}
	wg.Wait()
	if n := len(m.Calls()); n != 23 {
		t.Errorf("Calls() = %d, want 23", n)
	}
}

func TestCost(t *testing.T) {
	c, ok := Cost("claude-opus-5-5", Usage{InputTokens: 1_000_000, OutputTokens: 100_000, CacheReadTokens: 500_000})
	if !ok || math.Abs(c-(4+2+0.1)) > 1e-9 {
		t.Errorf("Cost = %v, %v; want 6.1", c, ok)
	}
	if _, ok := Cost("unknown", Usage{}); ok {
		t.Error("unknown model should be unpriced")
	}
	if got := (Usage{InputTokens: 1, Calls: 1}).Add(Usage{OutputTokens: 2, Calls: 1}); got.InputTokens != 1 || got.OutputTokens != 2 || got.Calls != 2 {
		t.Errorf("Add = %+v", got)
	}
}
