// Package evals measures the reviewer on a dataset of diffs with known bugs:
// precision (how many comments point at real problems), recall (how many
// known problems were found) and cost per run.
package evals

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Gabrielfr-bld/reviewbot/internal/config"
	"github.com/Gabrielfr-bld/reviewbot/internal/diff"
	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
	"github.com/Gabrielfr-bld/reviewbot/internal/llm"
	"github.com/Gabrielfr-bld/reviewbot/internal/review"
)

// Expected is a known problem in a case.
type Expected struct {
	File     string           `yaml:"file" json:"file"`
	Lines    [2]int           `yaml:"lines" json:"lines"`
	Category finding.Category `yaml:"category" json:"category"`
	Note     string           `yaml:"note" json:"note"`
}

// Case is one diff with its known problems. Cases without expected problems
// measure false positives.
type Case struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Diff        string     `json:"-"`
	Expected    []Expected `json:"expected"`
}

// LoadDataset reads every <dir>/<case>/{diff.patch,expected.yaml}.
func LoadDataset(dir string) ([]Case, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var cases []Case
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		base := filepath.Join(dir, e.Name())
		patch, err := os.ReadFile(filepath.Join(base, "diff.patch")) //nolint:gosec // dataset path
		if err != nil {
			return nil, fmt.Errorf("case %s: %w", e.Name(), err)
		}
		meta, err := os.ReadFile(filepath.Join(base, "expected.yaml")) //nolint:gosec // dataset path
		if err != nil {
			return nil, fmt.Errorf("case %s: %w", e.Name(), err)
		}
		c := Case{Name: e.Name(), Diff: string(patch)}
		if err := yaml.Unmarshal(meta, &c); err != nil {
			return nil, fmt.Errorf("case %s: expected.yaml: %w", e.Name(), err)
		}
		cases = append(cases, c)
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("no cases in %s", dir)
	}
	return cases, nil
}

// CaseResult is the score of one run of one case.
type CaseResult struct {
	Name string `json:"name"`
	Run  int    `json:"run"`
	// TP: known problems found; FP: comments that match no known problem;
	// FN: known problems missed.
	TP int `json:"tp"`
	FP int `json:"fp"`
	FN int `json:"fn"`
	// CategoryMatches counts true positives whose category also matched.
	CategoryMatches int               `json:"category_matches"`
	Findings        []finding.Finding `json:"findings"`
	Missed          []Expected        `json:"missed,omitempty"`
	Usage           llm.Usage         `json:"usage"`
	CostUSD         float64           `json:"cost_usd"`
	DurationMS      int64             `json:"duration_ms"`
	Error           string            `json:"error,omitempty"`
}

// Score matches findings to expected problems. A finding matches when it is
// on the same file and its line is inside the expected range widened by
// tolerance; each expected problem is matched at most once, and extra
// comments on an already found problem are neither rewarded nor punished.
// Category is reported separately because "resource leak" can fairly be a
// bug or a performance issue.
func Score(c Case, findings []finding.Finding, tolerance int) CaseResult {
	res := CaseResult{Name: c.Name, Findings: findings}
	matched := make([]bool, len(c.Expected))
	for _, f := range findings {
		hit := -1
		for i, e := range c.Expected {
			if f.Path == e.File && f.Line >= e.Lines[0]-tolerance && f.Line <= e.Lines[1]+tolerance {
				hit = i
				if !matched[i] {
					break
				}
			}
		}
		switch {
		case hit < 0:
			res.FP++
		case !matched[hit]:
			matched[hit] = true
			res.TP++
			if f.Category == c.Expected[hit].Category {
				res.CategoryMatches++
			}
		}
	}
	for i, e := range c.Expected {
		if !matched[i] {
			res.FN++
			res.Missed = append(res.Missed, e)
		}
	}
	return res
}

// Options configures Run.
type Options struct {
	Config    config.Config
	Runs      int
	Parallel  int
	Tolerance int
}

// Report aggregates every case result.
type Report struct {
	StartedAt time.Time    `json:"started_at"`
	Model     string       `json:"model"`
	Effort    string       `json:"effort"`
	Provider  string       `json:"provider"`
	Runs      int          `json:"runs"`
	Cases     int          `json:"cases"`
	Results   []CaseResult `json:"results"`
	Summary   Summary      `json:"summary"`
}

// Summary holds the headline numbers.
type Summary struct {
	TP              int     `json:"tp"`
	FP              int     `json:"fp"`
	FN              int     `json:"fn"`
	Precision       float64 `json:"precision"`
	Recall          float64 `json:"recall"`
	F1              float64 `json:"f1"`
	CategoryAcc     float64 `json:"category_accuracy"`
	CleanCasesFP    int     `json:"clean_cases_fp"`
	Errors          int     `json:"errors"`
	CostUSD         float64 `json:"cost_usd"`
	CostPerRunUSD   float64 `json:"cost_per_run_usd"`
	CostPerCaseUSD  float64 `json:"cost_per_case_usd"`
	InputTokens     int     `json:"input_tokens"`
	CacheReadTokens int     `json:"cache_read_tokens"`
	OutputTokens    int     `json:"output_tokens"`
	LatencyP50MS    int64   `json:"latency_p50_ms"`
	LatencyP95MS    int64   `json:"latency_p95_ms"`
}

// Run reviews every case opts.Runs times with the engine and scores it.
// Repeated runs show how stable the model's answers are.
func Run(ctx context.Context, eng *review.Engine, cases []Case, opts Options) (*Report, error) {
	opts.Runs = max(opts.Runs, 1)
	opts.Parallel = max(opts.Parallel, 1)
	rep := &Report{
		StartedAt: time.Now().UTC(), Model: opts.Config.Model, Effort: opts.Config.Effort,
		Provider: opts.Config.Provider, Runs: opts.Runs, Cases: len(cases),
	}

	type job struct {
		c   Case
		run int
	}
	jobs := make(chan job)
	results := make(chan CaseResult)
	var wg sync.WaitGroup
	for range opts.Parallel {
		wg.Go(func() {
			for j := range jobs {
				results <- runCase(ctx, eng, j.c, j.run, opts)
			}
		})
	}
	go func() {
		defer close(jobs)
		for run := 1; run <= opts.Runs; run++ {
			for _, c := range cases {
				select {
				case jobs <- job{c, run}:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	go func() { wg.Wait(); close(results) }()
	for r := range results {
		rep.Results = append(rep.Results, r)
	}
	if err := ctx.Err(); err != nil {
		return rep, err
	}
	sort.Slice(rep.Results, func(i, j int) bool {
		if rep.Results[i].Name != rep.Results[j].Name {
			return rep.Results[i].Name < rep.Results[j].Name
		}
		return rep.Results[i].Run < rep.Results[j].Run
	})
	rep.Summary = summarise(rep.Results, cases, opts.Runs)
	return rep, nil
}

func runCase(ctx context.Context, eng *review.Engine, c Case, run int, opts Options) CaseResult {
	files, err := diff.ParseString(c.Diff)
	if err != nil {
		return CaseResult{Name: c.Name, Run: run, FN: len(c.Expected), Error: err.Error()}
	}
	start := time.Now()
	res, err := eng.Review(ctx, review.Input{Files: files, Config: opts.Config, Title: c.Name})
	took := time.Since(start)
	if err != nil && res == nil {
		return CaseResult{Name: c.Name, Run: run, FN: len(c.Expected), Error: err.Error(), DurationMS: took.Milliseconds()}
	}
	score := Score(c, res.Findings, opts.Tolerance)
	score.Run = run
	score.Usage = res.Usage
	score.CostUSD = res.CostUSD
	score.DurationMS = took.Milliseconds()
	if err != nil {
		score.Error = err.Error()
	} else if len(res.ChunkErrors) > 0 {
		score.Error = errors.Join(res.ChunkErrors...).Error()
	}
	return score
}

func summarise(results []CaseResult, cases []Case, runs int) Summary {
	var s Summary
	clean := map[string]bool{}
	for _, c := range cases {
		if len(c.Expected) == 0 {
			clean[c.Name] = true
		}
	}
	var latencies []int64
	catMatches := 0
	for _, r := range results {
		s.TP += r.TP
		s.FP += r.FP
		s.FN += r.FN
		catMatches += r.CategoryMatches
		if clean[r.Name] {
			s.CleanCasesFP += r.FP
		}
		if r.Error != "" {
			s.Errors++
		}
		s.CostUSD += r.CostUSD
		s.InputTokens += r.Usage.InputTokens + r.Usage.CacheWriteTokens
		s.CacheReadTokens += r.Usage.CacheReadTokens
		s.OutputTokens += r.Usage.OutputTokens
		latencies = append(latencies, r.DurationMS)
	}
	s.Precision = ratio(s.TP, s.TP+s.FP)
	s.Recall = ratio(s.TP, s.TP+s.FN)
	if s.Precision+s.Recall > 0 {
		s.F1 = 2 * s.Precision * s.Recall / (s.Precision + s.Recall)
	}
	s.CategoryAcc = ratio(catMatches, s.TP)
	s.CostPerRunUSD = s.CostUSD / float64(runs)
	if len(results) > 0 {
		s.CostPerCaseUSD = s.CostUSD / float64(len(results))
	}
	slices.Sort(latencies)
	s.LatencyP50MS = percentile(latencies, 0.50)
	s.LatencyP95MS = percentile(latencies, 0.95)
	return s
}

func ratio(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(p*float64(len(sorted)))) - 1
	return sorted[max(i, 0)]
}

// Markdown renders the report for the README or a PR comment.
func (r *Report) Markdown() string {
	var b strings.Builder
	s := r.Summary
	fmt.Fprintf(&b, "### Eval results: %s (effort %s), %d cases x %d run(s)\n\n", r.Model, r.Effort, r.Cases, r.Runs)
	b.WriteString("| Precision | Recall | F1 | Category acc. | FP on clean diffs | Cost / run | Cost / case | p50 / p95 latency |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|\n")
	fmt.Fprintf(&b, "| %.0f%% | %.0f%% | %.2f | %.0f%% | %d | $%.4f | $%.4f | %.1fs / %.1fs |\n\n",
		100*s.Precision, 100*s.Recall, s.F1, 100*s.CategoryAcc, s.CleanCasesFP,
		s.CostPerRunUSD, s.CostPerCaseUSD, float64(s.LatencyP50MS)/1000, float64(s.LatencyP95MS)/1000)
	fmt.Fprintf(&b, "Tokens: %d input, %d cache reads, %d output. Errors: %d.\n\n", s.InputTokens, s.CacheReadTokens, s.OutputTokens, s.Errors)

	b.WriteString("| Case | Run | TP | FP | FN | Cost | Notes |\n|---|---|---|---|---|---|---|\n")
	for _, c := range r.Results {
		var notes []string
		for _, m := range c.Missed {
			notes = append(notes, "missed: "+m.Note)
		}
		if c.Error != "" {
			notes = append(notes, "error: "+firstLine(c.Error))
		}
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %d | $%.4f | %s |\n", c.Name, c.Run, c.TP, c.FP, c.FN, c.CostUSD, strings.Join(notes, "; "))
	}
	return b.String()
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
