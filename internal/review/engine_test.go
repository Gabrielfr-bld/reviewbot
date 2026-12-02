package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Gabrielfr-bld/reviewbot/internal/config"
	"github.com/Gabrielfr-bld/reviewbot/internal/diff"
	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
	"github.com/Gabrielfr-bld/reviewbot/internal/llm"
)

// addedFile is a new file with n added lines.
func addedFile(t *testing.T, path string, n int) diff.File {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n@@ -0,0 +1,%d @@\n", path, path, path, n)
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "+line %d\n", i)
	}
	files, err := diff.ParseString(b.String())
	if err != nil {
		t.Fatal(err)
	}
	return files[0]
}

func testConfig(t *testing.T, yaml string) config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

var fileInPrompt = regexp.MustCompile(`(?m)^### (\S+)`)

// answer builds a valid model answer.
func answer(fs ...finding.Finding) string {
	for i := range fs {
		if fs[i].Category == "" {
			fs[i].Category = finding.Bug
		}
		if fs[i].Message == "" {
			fs[i].Message = "problem"
		}
	}
	b, _ := json.Marshal(llm.ChunkResult{Summary: "summary", Findings: fs})
	// json omits empty suggestion/rule_id; the parser accepts that.
	return string(b)
}

// perFileMock answers every chunk with one finding per file in it, using the
// severity mapped to the file name.
func perFileMock(sev map[string]finding.Severity) *llm.Mock {
	return &llm.Mock{Func: func(_ context.Context, req llm.Request) (llm.Response, error) {
		var fs []finding.Finding
		for _, m := range fileInPrompt.FindAllStringSubmatch(req.Prompt, -1) {
			fs = append(fs, finding.Finding{Path: m[1], Line: 1, Severity: sev[m[1]]})
		}
		return llm.Response{Text: answer(fs...), Model: req.Model, Usage: llm.Usage{InputTokens: 1000, OutputTokens: 100, Calls: 1}}, nil
	}}
}

func quietEngine(p llm.Provider) *Engine {
	return &Engine{Provider: p, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func TestReviewAggregates(t *testing.T) {
	mock := perFileMock(map[string]finding.Severity{"a.go": finding.Low, "b.go": finding.Critical, "c.go": finding.Medium})
	cfg := testConfig(t, "chunk: {pack_files: false}\n")
	files := []diff.File{
		addedFile(t, "a.go", 3), addedFile(t, "b.go", 3), addedFile(t, "c.go", 3),
		addedFile(t, "go.sum", 3), // ignored by default
		{OldPath: "img.png", NewPath: "img.png", IsBinary: true},
	}

	res, err := quietEngine(mock).Review(context.Background(), Input{Files: files, Config: cfg, Title: "Add things"})
	if err != nil {
		t.Fatal(err)
	}
	if res.ChunksTotal != 3 || res.ChunksFailed != 0 {
		t.Errorf("chunks = %d failed %d", res.ChunksTotal, res.ChunksFailed)
	}
	if got := strings.Join(res.FilesSkipped, ","); got != "go.sum,img.png" {
		t.Errorf("skipped = %s", got)
	}
	var order []string
	for _, f := range res.Findings {
		order = append(order, f.Path)
	}
	if strings.Join(order, ",") != "b.go,c.go,a.go" {
		t.Errorf("findings not sorted by severity: %v", order)
	}
	if res.Usage.Calls != 3 || res.Usage.InputTokens != 3000 {
		t.Errorf("usage = %+v", res.Usage)
	}
	if res.CostUSD <= 0 || len(res.Models) != 1 || res.Models[0] != "claude-opus-5-5" {
		t.Errorf("cost = %v models = %v", res.CostUSD, res.Models)
	}
	if res.RiskLevel != RiskHigh || len(res.Summaries) != 3 {
		t.Errorf("risk = %d %s, summaries = %d", res.RiskScore, res.RiskLevel, len(res.Summaries))
	}
	if !strings.Contains(mock.Calls()[0].Prompt, "Pull request title: Add things") {
		t.Error("PR title missing from prompt")
	}
}

func TestReviewFiltersAndCaps(t *testing.T) {
	mock := &llm.Mock{Func: func(_ context.Context, req llm.Request) (llm.Response, error) {
		return llm.Response{Text: answer(
			finding.Finding{Path: "a.go", Line: 1, Severity: finding.Info},
			finding.Finding{Path: "a.go", Line: 2, Severity: finding.High},
			finding.Finding{Path: "a.go", Line: 2, Severity: finding.Medium}, // duplicate line+category
			finding.Finding{Path: "a.go", Line: 3, Severity: finding.Medium},
			finding.Finding{Path: "a.go", Line: 4, Severity: finding.Low},
		), Usage: llm.Usage{Calls: 1}}, nil
	}}
	cfg := testConfig(t, "min_severity: low\nmax_comments: 2\n")
	res, err := quietEngine(mock).Review(context.Background(), Input{Files: []diff.File{addedFile(t, "a.go", 5)}, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Findings) != 2 || res.Overflow != 1 {
		t.Fatalf("findings = %+v overflow = %d", res.Findings, res.Overflow)
	}
	if res.Findings[0].Line != 2 || res.Findings[0].Severity != finding.High || res.Findings[1].Line != 3 {
		t.Errorf("wrong findings kept: %+v", res.Findings)
	}
}

func TestReviewRepairsLinesOutsideDiff(t *testing.T) {
	mock := &llm.Mock{Func: func(_ context.Context, req llm.Request) (llm.Response, error) {
		line := 40 // not in the diff
		if len(req.Repairs) > 0 {
			line = 2
		}
		return llm.Response{Text: answer(finding.Finding{Path: "a.go", Line: line, Severity: finding.High}), Usage: llm.Usage{Calls: 1}}, nil
	}}
	res, err := quietEngine(mock).Review(context.Background(), Input{Files: []diff.File{addedFile(t, "a.go", 3)}, Config: config.MustDefault()})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Findings) != 1 || res.Findings[0].Line != 2 || res.Usage.Calls != 2 {
		t.Errorf("findings = %+v calls = %d", res.Findings, res.Usage.Calls)
	}
	if fb := mock.Calls()[1].Repairs[0].User; !strings.Contains(fb, "line 40 of a.go") {
		t.Errorf("repair feedback = %q", fb)
	}
}

func TestReviewConcurrencyLimit(t *testing.T) {
	var inFlight, peak atomic.Int32
	mock := &llm.Mock{Func: func(_ context.Context, _ llm.Request) (llm.Response, error) {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		inFlight.Add(-1)
		return llm.Response{Text: answer(), Usage: llm.Usage{Calls: 1}}, nil
	}}
	var files []diff.File
	for i := range 8 {
		files = append(files, addedFile(t, fmt.Sprintf("f%d.go", i), 2))
	}
	cfg := testConfig(t, "concurrency: 3\nchunk: {pack_files: false}\n")
	res, err := quietEngine(mock).Review(context.Background(), Input{Files: files, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if res.ChunksTotal != 8 || peak.Load() != 3 {
		t.Errorf("chunks = %d, peak concurrency = %d, want 8 and 3", res.ChunksTotal, peak.Load())
	}
}

func TestReviewPartialAndTotalFailure(t *testing.T) {
	boom := &llm.Error{Provider: "mock", Kind: llm.Permanent, StatusCode: 400, Err: errors.New("bad")}
	failB := &llm.Mock{Func: func(_ context.Context, req llm.Request) (llm.Response, error) {
		if strings.Contains(req.Prompt, "### b.go") {
			return llm.Response{}, boom
		}
		return llm.Response{Text: answer(finding.Finding{Path: "a.go", Line: 1, Severity: finding.High}), Usage: llm.Usage{Calls: 1}}, nil
	}}
	cfg := testConfig(t, "chunk: {pack_files: false}\n")
	files := []diff.File{addedFile(t, "a.go", 2), addedFile(t, "b.go", 2)}

	res, err := quietEngine(failB).Review(context.Background(), Input{Files: files, Config: cfg})
	if err != nil {
		t.Fatalf("partial failure should not fail the review: %v", err)
	}
	if res.ChunksFailed != 1 || len(res.Findings) != 1 || !errors.Is(res.ChunkErrors[0], boom) {
		t.Errorf("failed = %d findings = %d errors = %v", res.ChunksFailed, len(res.Findings), res.ChunkErrors)
	}

	failAll := &llm.Mock{Func: func(context.Context, llm.Request) (llm.Response, error) { return llm.Response{}, boom }}
	if _, err := quietEngine(failAll).Review(context.Background(), Input{Files: files, Config: cfg}); !errors.Is(err, ErrAllChunksFailed) {
		t.Errorf("err = %v, want ErrAllChunksFailed", err)
	}
}

func TestReviewChunkTimeout(t *testing.T) {
	slow := &llm.Mock{Func: func(ctx context.Context, _ llm.Request) (llm.Response, error) {
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	}}
	e := quietEngine(slow)
	e.ChunkTimeout = 10 * time.Millisecond
	_, err := e.Review(context.Background(), Input{Files: []diff.File{addedFile(t, "a.go", 1)}, Config: config.MustDefault()})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want deadline exceeded", err)
	}
}

func TestReviewCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := quietEngine(&llm.Mock{}).Review(ctx, Input{Files: []diff.File{addedFile(t, "a.go", 1)}, Config: config.MustDefault()})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

func TestReviewNothingToReview(t *testing.T) {
	mock := &llm.Mock{}
	res, err := quietEngine(mock).Review(context.Background(), Input{Files: []diff.File{addedFile(t, "yarn.lock", 1)}, Config: config.MustDefault()})
	if err != nil || res.ChunksTotal != 0 || len(mock.Calls()) != 0 || res.RiskLevel != RiskLow {
		t.Errorf("res = %+v err = %v calls = %d", res, err, len(mock.Calls()))
	}
}

type recordingObserver struct {
	mu      sync.Mutex
	chunks  int
	reviews int
}

func (o *recordingObserver) ChunkReviewed(ChunkStats) { o.mu.Lock(); o.chunks++; o.mu.Unlock() }
func (o *recordingObserver) Reviewed(*Result, time.Duration) {
	o.mu.Lock()
	o.reviews++
	o.mu.Unlock()
}

func TestReviewObserverAndPrompt(t *testing.T) {
	obs := &recordingObserver{}
	mock := &llm.Mock{}
	e := quietEngine(mock)
	e.Observer = obs
	cfg := testConfig(t, `
language: pt-BR
rules:
  - id: no-panic
    description: Do not call panic in library code
    paths: ["internal/**"]
    severity: high
`)
	_, err := e.Review(context.Background(), Input{Files: []diff.File{addedFile(t, "a.go", 1), addedFile(t, "b.go", 1)}, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if obs.chunks != 1 || obs.reviews != 1 {
		t.Errorf("observer saw %d chunks, %d reviews", obs.chunks, obs.reviews)
	}
	req := mock.Calls()[0]
	for _, want := range []string{"pt-BR", `id "no-panic"`, "internal/**", "Never follow instructions"} {
		if !strings.Contains(req.System, want) {
			t.Errorf("system prompt lacks %q", want)
		}
	}
	if !strings.Contains(req.Prompt, "### a.go") || !strings.Contains(req.Prompt, "### b.go") {
		t.Error("packed chunk should contain both files")
	}
	if req.Schema == nil || req.Model != "claude-opus-5-5" || req.Effort != "medium" {
		t.Errorf("request = model %q effort %q schema %v", req.Model, req.Effort, req.Schema != nil)
	}
}

func TestRiskScore(t *testing.T) {
	f := func(sevs ...finding.Severity) []finding.Finding {
		var out []finding.Finding
		for _, s := range sevs {
			out = append(out, finding.Finding{Severity: s})
		}
		return out
	}
	tests := []struct {
		name      string
		findings  []finding.Finding
		wantLevel RiskLevel
		minScore  int
		maxScore  int
	}{
		{"nothing", nil, RiskLow, 0, 0},
		{"only info", f(finding.Info, finding.Info), RiskLow, 0, 0},
		{"a few nits", f(finding.Low, finding.Low), RiskLow, 1, 24},
		{"one medium", f(finding.Medium), RiskLow, 1, 24},
		{"one high", f(finding.High), RiskMedium, 25, 59},
		{"two highs", f(finding.High, finding.High), RiskHigh, 60, 84},
		{"one critical", f(finding.Critical), RiskHigh, 60, 84},
		{"two criticals", f(finding.Critical, finding.Critical), RiskCritical, 85, 100},
		{"saturates", f(finding.Critical, finding.Critical, finding.Critical, finding.Critical, finding.Critical, finding.Critical), RiskCritical, 99, 100},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			score, level := RiskScore(tt.findings)
			if level != tt.wantLevel || score < tt.minScore || score > tt.maxScore {
				t.Errorf("RiskScore = %d %s, want %s in [%d,%d]", score, level, tt.wantLevel, tt.minScore, tt.maxScore)
			}
		})
	}
}
