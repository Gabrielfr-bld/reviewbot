package evals

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"strings"
	"testing"

	"github.com/Gabrielfr-bld/reviewbot/internal/config"
	"github.com/Gabrielfr-bld/reviewbot/internal/diff"
	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
	"github.com/Gabrielfr-bld/reviewbot/internal/llm"
	"github.com/Gabrielfr-bld/reviewbot/internal/review"
)

func TestScore(t *testing.T) {
	c := Case{Name: "c", Expected: []Expected{
		{File: "a.go", Lines: [2]int{10, 12}, Category: finding.Bug},
		{File: "b.go", Lines: [2]int{5, 5}, Category: finding.Security},
	}}
	f := func(path string, line int, cat finding.Category) finding.Finding {
		return finding.Finding{Path: path, Line: line, Category: cat, Severity: finding.High}
	}
	tests := []struct {
		name               string
		findings           []finding.Finding
		tp, fp, fn, catHit int
	}{
		{"nothing found", nil, 0, 0, 2, 0},
		{"exact hits", []finding.Finding{f("a.go", 11, finding.Bug), f("b.go", 5, finding.Security)}, 2, 0, 0, 2},
		{"within tolerance, wrong category", []finding.Finding{f("a.go", 14, finding.Performance)}, 1, 0, 1, 0},
		{"outside tolerance", []finding.Finding{f("a.go", 15, finding.Bug)}, 0, 1, 2, 0},
		{"wrong file", []finding.Finding{f("c.go", 11, finding.Bug)}, 0, 1, 2, 0},
		{"duplicate on found bug is neutral", []finding.Finding{f("a.go", 10, finding.Bug), f("a.go", 12, finding.Bug)}, 1, 0, 1, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := Score(c, tt.findings, 2)
			if r.TP != tt.tp || r.FP != tt.fp || r.FN != tt.fn || r.CategoryMatches != tt.catHit {
				t.Errorf("Score = tp %d fp %d fn %d cat %d, want %d %d %d %d", r.TP, r.FP, r.FN, r.CategoryMatches, tt.tp, tt.fp, tt.fn, tt.catHit)
			}
			if len(r.Missed) != r.FN {
				t.Errorf("missed list has %d entries for %d FN", len(r.Missed), r.FN)
			}
		})
	}
}

func TestLoadDataset(t *testing.T) {
	cases, err := LoadDataset("../../evals/dataset")
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) < 10 {
		t.Fatalf("only %d cases", len(cases))
	}
	clean := 0
	for _, c := range cases {
		if len(c.Expected) == 0 {
			clean++
		}
		for _, e := range c.Expected {
			if !e.Category.Valid() || e.Lines[0] < 1 || e.Lines[1] < e.Lines[0] {
				t.Errorf("%s: bad expectation %+v", c.Name, e)
			}
		}
	}
	if clean == 0 {
		t.Error("dataset needs clean cases to measure false positives")
	}
}

// TestDatasetLinesAreCommentable guards the dataset itself: every expected
// line must be a line the reviewer is allowed to comment on.
func TestDatasetLinesAreCommentable(t *testing.T) {
	cases, err := LoadDataset("../../evals/dataset")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		res, err := (&review.Engine{Provider: oracle(c), Logger: quiet()}).Review(context.Background(), review.Input{
			Files: mustParse(t, c.Diff), Config: config.MustDefault(),
		})
		if err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		if s := Score(c, res.Findings, 0); s.FN != 0 {
			t.Errorf("%s: oracle answer rejected, missed %+v", c.Name, s.Missed)
		}
	}
}

func TestRunPerfectAndNoisyReviewers(t *testing.T) {
	cases, err := LoadDataset("../../evals/dataset")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.MustDefault()

	// A reviewer that answers with exactly the expected findings.
	perfect := &review.Engine{Logger: quiet(), Provider: &llm.Mock{Func: func(ctx context.Context, req llm.Request) (llm.Response, error) {
		for _, c := range cases {
			if strings.Contains(req.Prompt, "Pull request title: "+c.Name+"\n") {
				return oracle(c).Complete(ctx, req)
			}
		}
		return llm.Response{Text: `{"summary":"","findings":[]}`}, nil
	}}}
	rep, err := Run(context.Background(), perfect, cases, Options{Config: cfg, Runs: 2, Parallel: 4})
	if err != nil {
		t.Fatal(err)
	}
	s := rep.Summary
	if s.Precision != 1 || s.Recall != 1 || s.F1 != 1 || s.CleanCasesFP != 0 || len(rep.Results) != 2*len(cases) {
		t.Errorf("perfect reviewer summary = %+v (results %d)", s, len(rep.Results))
	}
	if s.CostUSD <= 0 || s.CostPerRunUSD*2 != s.CostUSD {
		t.Errorf("cost = %v per run %v", s.CostUSD, s.CostPerRunUSD)
	}

	// A reviewer that never finds anything has zero recall.
	silent := &review.Engine{Logger: quiet(), Provider: &llm.Mock{}}
	rep, err = Run(context.Background(), silent, cases, Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Summary.Recall != 0 || rep.Summary.Precision != 0 || rep.Summary.FN == 0 {
		t.Errorf("silent reviewer summary = %+v", rep.Summary)
	}
	md := rep.Markdown()
	for _, want := range []string{"| Precision |", "missed: SQL injection", "go-sql-injection"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q", want)
		}
	}
	if _, err := json.Marshal(rep); err != nil {
		t.Fatal(err)
	}
}

func TestPercentile(t *testing.T) {
	xs := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	if percentile(xs, 0.5) != 5 || percentile(xs, 0.95) != 10 || percentile(nil, 0.5) != 0 {
		t.Error("percentile")
	}
	if ratio(1, 0) != 0 || math.Abs(ratio(1, 3)-0.3333) > 1e-3 {
		t.Error("ratio")
	}
}

// oracle answers with the case's expected findings.
func oracle(c Case) llm.Provider {
	var fs []finding.Finding
	for _, e := range c.Expected {
		fs = append(fs, finding.Finding{Path: e.File, Line: e.Lines[0], Category: e.Category, Severity: finding.High, Message: e.Note})
	}
	body, _ := json.Marshal(llm.ChunkResult{Summary: c.Description, Findings: fs})
	return &llm.Mock{Func: func(_ context.Context, req llm.Request) (llm.Response, error) {
		return llm.Response{Text: string(body), Model: req.Model, Usage: llm.Usage{InputTokens: 1500, OutputTokens: 200, Calls: 1}}, nil
	}}
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func mustParse(t *testing.T, patch string) []diff.File {
	t.Helper()
	files, err := diff.ParseString(patch)
	if err != nil {
		t.Fatal(err)
	}
	return files
}
