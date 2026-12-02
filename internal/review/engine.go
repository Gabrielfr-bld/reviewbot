// Package review is the core of the reviewer: it turns a diff and a
// repository configuration into validated, prioritised findings. It knows
// nothing about GitHub; the server and the Action adapt their inputs to it.
package review

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/Gabrielfr-bld/reviewbot/internal/config"
	"github.com/Gabrielfr-bld/reviewbot/internal/diff"
	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
	"github.com/Gabrielfr-bld/reviewbot/internal/llm"
)

// Observer receives measurements; the metrics package implements it.
type Observer interface {
	ChunkReviewed(c ChunkStats)
	Reviewed(r *Result, took time.Duration)
}

// ChunkStats describes one LLM call sequence for a chunk.
type ChunkStats struct {
	Provider string
	Model    string
	Usage    llm.Usage
	CostUSD  float64
	Repairs  int
	// Invalid is true when some findings were dropped after the last repair.
	Invalid  bool
	Duration time.Duration
	Err      error
}

type noopObserver struct{}

func (noopObserver) ChunkReviewed(ChunkStats)        {}
func (noopObserver) Reviewed(*Result, time.Duration) {}

// Engine reviews diffs. The zero value is not usable; set Provider or
// Providers.
type Engine struct {
	// Provider is used when Providers has no entry for Config.Provider.
	Provider llm.Provider
	// Providers maps the provider names a repository can select in its
	// config to implementations.
	Providers map[string]llm.Provider
	Logger    *slog.Logger
	Observer  Observer
	// ChunkTimeout bounds the work on one chunk, repairs and retries
	// included. Defaults to 3 minutes.
	ChunkTimeout time.Duration
	// MaxRepairs is how many times an invalid answer is sent back to the
	// model. Defaults to 2.
	MaxRepairs int
	// MaxOutputTokens per call. Defaults to 16000 (adaptive thinking shares it).
	MaxOutputTokens int
}

// Input is one review request.
type Input struct {
	// Files is the diff to review (the incremental diff on later pushes).
	Files  []diff.File
	Config config.Config
	// Title and Body give the model the author's intent.
	Title string
	Body  string
	// Known holds fingerprints already posted on the PR; matching findings
	// are not repeated.
	Known map[string]bool
	// Previous holds severities posted on earlier pushes, so the risk score
	// covers the whole PR.
	Previous map[finding.Severity]int
}

// Result is the outcome of a review.
type Result struct {
	// Findings are the comments to post, most severe first, capped at
	// Config.MaxComments.
	Findings []finding.Finding
	// Overflow counts valid findings left out by the cap.
	Overflow int
	// Duplicates counts findings dropped because they were already posted.
	Duplicates int
	// Summaries holds one summary per chunk, in diff order.
	Summaries []string
	RiskScore int
	RiskLevel RiskLevel

	FilesReviewed []string
	FilesSkipped  []string
	ChunksTotal   int
	ChunksFailed  int
	// ChunkErrors are the failures of individual chunks; a partial review is
	// still published.
	ChunkErrors []error

	Usage   llm.Usage
	CostUSD float64
	// Models lists the models that answered (more than one after a fallback).
	Models []string
}

// ErrAllChunksFailed is returned when nothing could be reviewed.
var ErrAllChunksFailed = errors.New("every chunk failed")

type chunkOutcome struct {
	result llm.ChunkResult
	stats  ChunkStats
}

// Review runs the review. It returns an error only when no chunk could be
// reviewed or the context ends; otherwise failures are reported in the
// Result so a partial review can still be posted.
func (e *Engine) Review(ctx context.Context, in Input) (*Result, error) {
	start := time.Now()
	log := e.logger()
	cfg := &in.Config
	res := &Result{}

	var files []diff.File
	for i := range in.Files {
		f := &in.Files[i]
		switch {
		case f.IsBinary, f.Status == diff.DeletedFile, len(f.Hunks) == 0, cfg.Ignored(f.Path()):
			res.FilesSkipped = append(res.FilesSkipped, f.Path())
		default:
			files = append(files, *f)
			res.FilesReviewed = append(res.FilesReviewed, f.Path())
		}
	}

	provider, err := e.providerFor(cfg.Provider)
	if err != nil {
		return nil, err
	}

	chunks := diff.Split(files, diff.ChunkOptions{MaxTokens: cfg.Chunk.MaxTokens, PackFiles: cfg.Chunk.PackFiles})
	res.ChunksTotal = len(chunks)
	if len(chunks) == 0 {
		res.RiskScore, res.RiskLevel = RiskScore(nil)
		e.observer().Reviewed(res, time.Since(start))
		return res, nil
	}
	log.InfoContext(ctx, "review started", "files", len(files), "skipped", len(res.FilesSkipped), "chunks", len(chunks))

	system := systemPrompt(cfg)
	outcomes := make([]chunkOutcome, len(chunks))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(cfg.Concurrency, len(chunks)) {
		wg.Go(func() {
			for i := range jobs {
				outcomes[i] = e.reviewChunk(ctx, provider, &in, system, chunks, i)
			}
		})
	}
feed:
	for i := range chunks {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("review canceled: %w", err)
	}

	var all []finding.Finding
	models := map[string]bool{}
	for i, o := range outcomes {
		res.Usage = res.Usage.Add(o.stats.Usage)
		res.CostUSD += o.stats.CostUSD
		if o.stats.Model != "" && !models[o.stats.Model] {
			models[o.stats.Model] = true
			res.Models = append(res.Models, o.stats.Model)
		}
		if o.stats.Err != nil {
			res.ChunksFailed++
			res.ChunkErrors = append(res.ChunkErrors, fmt.Errorf("chunk %d (%v): %w", i+1, chunks[i].Paths(), o.stats.Err))
			continue
		}
		if o.result.Summary != "" {
			res.Summaries = append(res.Summaries, o.result.Summary)
		}
		all = append(all, o.result.Findings...)
	}
	if res.ChunksFailed == res.ChunksTotal {
		e.observer().Reviewed(res, time.Since(start))
		return res, fmt.Errorf("%w: %w", ErrAllChunksFailed, errors.Join(res.ChunkErrors...))
	}

	lines := lineIndex(files)
	for i := range all {
		all[i].Fingerprint = Fingerprint(all[i], lines[all[i].Path][all[i].Line])
	}
	all = prioritise(all, cfg.MinSeverity)
	fresh := all[:0]
	for _, f := range all {
		if in.Known[f.Fingerprint] {
			res.Duplicates++
			continue
		}
		fresh = append(fresh, f)
	}
	all = fresh
	res.RiskScore, res.RiskLevel = RiskScore(withPrevious(all, in.Previous))
	if len(all) > cfg.MaxComments {
		res.Overflow = len(all) - cfg.MaxComments
		all = all[:cfg.MaxComments]
	}
	res.Findings = all

	took := time.Since(start)
	e.observer().Reviewed(res, took)
	log.InfoContext(ctx, "review finished",
		"findings", len(res.Findings), "overflow", res.Overflow, "risk", res.RiskScore,
		"chunks_failed", res.ChunksFailed, "input_tokens", res.Usage.InputTokens,
		"output_tokens", res.Usage.OutputTokens, "cost_usd", res.CostUSD, "took", took)
	return res, nil
}

func (e *Engine) reviewChunk(ctx context.Context, provider llm.Provider, in *Input, system string, chunks []diff.Chunk, i int) chunkOutcome {
	timeout := cmp.Or(e.ChunkTimeout, 3*time.Minute)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	chunk := chunks[i]
	req := llm.Request{
		Model:     in.Config.Model,
		Effort:    in.Config.Effort,
		System:    system,
		Prompt:    userPrompt(in, chunk, i, len(chunks)),
		Schema:    llm.ResultSchema(),
		MaxTokens: cmp.Or(e.MaxOutputTokens, 16000),
	}
	start := time.Now()
	gen, err := llm.Generate(ctx, provider, req, validatorFor(chunk), cmp.Or(e.MaxRepairs, 2))
	stats := ChunkStats{
		Provider: provider.Name(),
		Model:    cmp.Or(gen.Model, in.Config.Model),
		Usage:    gen.Usage,
		Repairs:  gen.Repairs,
		Invalid:  gen.Invalid != nil,
		Duration: time.Since(start),
		Err:      err,
	}
	stats.CostUSD, _ = llm.Cost(stats.Model, gen.Usage)
	e.observer().ChunkReviewed(stats)

	log := e.logger().With("chunk", i+1, "files", chunk.Paths())
	switch {
	case err != nil:
		log.WarnContext(ctx, "chunk failed", "err", err, "kind", llm.KindOf(err).String())
	case gen.Invalid != nil:
		log.WarnContext(ctx, "chunk answer partly invalid", "repairs", gen.Repairs, "err", gen.Invalid)
	default:
		log.DebugContext(ctx, "chunk reviewed", "findings", len(gen.Result.Findings), "repairs", gen.Repairs, "took", stats.Duration)
	}
	return chunkOutcome{result: gen.Result, stats: stats}
}

// validatorFor accepts only findings anchored to a commentable line of a file
// in the chunk. GitHub rejects the whole review if one inline comment points
// outside the diff, so this check protects the publish step too.
func validatorFor(chunk diff.Chunk) llm.ValidateFunc {
	lines := map[string]map[int]bool{}
	for _, s := range chunk.Sections {
		f := diff.File{Hunks: s.Hunks}
		if lines[s.Path] == nil {
			lines[s.Path] = map[int]bool{}
		}
		for n := range f.CommentableLines() {
			lines[s.Path][n] = true
		}
	}
	return func(f finding.Finding) error {
		fileLines, ok := lines[f.Path]
		if !ok {
			return fmt.Errorf("file %q is not in this part of the diff", f.Path)
		}
		if !fileLines[f.Line] {
			return fmt.Errorf("line %d of %s is not an added or context line in the diff", f.Line, f.Path)
		}
		return nil
	}
}

// prioritise drops findings below minimum, merges duplicates on the same line
// and category (overlapping chunks or repeated answers), and sorts the rest
// by severity, then path and line.
func prioritise(all []finding.Finding, minimum finding.Severity) []finding.Finding {
	type key struct {
		path string
		line int
		cat  finding.Category
	}
	best := map[key]finding.Finding{}
	var order []key
	for _, f := range all {
		if !f.Severity.AtLeast(minimum) {
			continue
		}
		k := key{f.Path, f.Line, f.Category}
		cur, seen := best[k]
		if !seen {
			order = append(order, k)
		}
		if !seen || f.Severity.Rank() > cur.Severity.Rank() {
			best[k] = f
		}
	}
	out := make([]finding.Finding, 0, len(order))
	for _, k := range order {
		out = append(out, best[k])
	}
	slices.SortStableFunc(out, func(a, b finding.Finding) int {
		return cmp.Or(
			cmp.Compare(b.Severity.Rank(), a.Severity.Rank()),
			cmp.Compare(a.Path, b.Path),
			cmp.Compare(a.Line, b.Line),
		)
	})
	return out
}

func (e *Engine) logger() *slog.Logger {
	if e.Logger != nil {
		return e.Logger
	}
	return slog.Default()
}

func (e *Engine) observer() Observer {
	if e.Observer != nil {
		return e.Observer
	}
	return noopObserver{}
}

// withPrevious adds placeholder findings for severities posted on earlier
// pushes so RiskScore sees the whole PR.
func withPrevious(current []finding.Finding, previous map[finding.Severity]int) []finding.Finding {
	out := append([]finding.Finding(nil), current...)
	for sev, n := range previous {
		for range n {
			out = append(out, finding.Finding{Severity: sev})
		}
	}
	return out
}

func (e *Engine) providerFor(name string) (llm.Provider, error) {
	if p, ok := e.Providers[name]; ok {
		return p, nil
	}
	if e.Provider != nil {
		return e.Provider, nil
	}
	return nil, fmt.Errorf("provider %q is not configured", name)
}
