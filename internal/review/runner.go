package review

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"

	"github.com/Gabrielfr-bld/reviewbot/internal/config"
	"github.com/Gabrielfr-bld/reviewbot/internal/diff"
	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
)

// PullRequest is the subset of PR data the reviewer needs.
type PullRequest struct {
	Number  int
	Title   string
	Body    string
	BaseSHA string
	HeadSHA string
}

// Comment is an inline comment on the new side of the diff.
type Comment struct {
	Path string
	Line int
	Body string
}

// Existing is what the reviewer already posted on the PR.
type Existing struct {
	Fingerprints map[string]bool
	// SummaryID is 0 when there is no summary comment yet.
	SummaryID   int64
	SummaryBody string
}

// ErrNoIncrementalDiff tells the runner to fall back to the full diff, for
// example after a force-push removed the last reviewed commit.
var ErrNoIncrementalDiff = errors.New("incremental diff unavailable")

// Platform is the port the core uses to talk to a code host. The GitHub App
// and the GitHub Action both implement it, which is how they share the core.
type Platform interface {
	PullRequest(ctx context.Context) (PullRequest, error)
	// Diff returns the unified diff between two commits (three-dot
	// semantics). Implementations return ErrNoIncrementalDiff when base is
	// not an ancestor of head.
	Diff(ctx context.Context, base, head string) (string, error)
	// ConfigFile returns .reviewbot.yaml at ref, or nil when it is absent.
	ConfigFile(ctx context.Context, ref string) ([]byte, error)
	Existing(ctx context.Context) (Existing, error)
	CreateReview(ctx context.Context, commitSHA, body string, comments []Comment) error
	UpsertSummary(ctx context.Context, id int64, body string) error
}

// Runner drives one review of one pull request end to end.
type Runner struct {
	Engine *Engine
	Logger *slog.Logger
	// Override, if set, adjusts the loaded config (Action inputs, env).
	Override func(*config.Config)
}

// Outcome reports what Run did.
type Outcome struct {
	Skipped     bool
	Reason      string
	Incremental bool
	Result      *Result
}

// Run reviews the PR. On later pushes only the commits since the last review
// are reviewed and findings already posted are not repeated.
func (r *Runner) Run(ctx context.Context, p Platform) (*Outcome, error) {
	log := r.Logger
	if log == nil {
		log = slog.Default()
	}
	pr, err := p.PullRequest(ctx)
	if err != nil {
		return nil, fmt.Errorf("load pull request: %w", err)
	}
	log = log.With("pr", pr.Number, "head", short(pr.HeadSHA))

	existing, err := p.Existing(ctx)
	if err != nil {
		return nil, fmt.Errorf("load existing comments: %w", err)
	}
	var state State
	if existing.SummaryBody != "" {
		if state, err = DecodeState(existing.SummaryBody); err != nil {
			log.WarnContext(ctx, "ignoring unreadable state", "err", err)
			state = State{}
		}
	}
	if state.SHA == pr.HeadSHA {
		return &Outcome{Skipped: true, Reason: "head already reviewed"}, nil
	}

	// The config is read from the base branch, not the PR head: otherwise a
	// PR could disable its own review, ignore every file or switch to an
	// expensive model.
	cfg, err := r.loadConfig(ctx, p, pr.BaseSHA)
	if err != nil {
		return nil, err
	}

	fullText, err := p.Diff(ctx, pr.BaseSHA, pr.HeadSHA)
	if err != nil {
		return nil, fmt.Errorf("load diff: %w", err)
	}
	full, err := diff.ParseString(fullText)
	if err != nil {
		return nil, fmt.Errorf("parse diff: %w", err)
	}
	toReview, incremental := full, false
	if state.SHA != "" {
		if inc, ok := r.incrementalFiles(ctx, p, log, state.SHA, pr.HeadSHA, full); ok {
			toReview, incremental = inc, true
		}
	}
	log.InfoContext(ctx, "reviewing", "incremental", incremental, "files", len(toReview))

	res, err := r.Engine.Review(ctx, Input{
		Files: toReview, Config: cfg, Title: pr.Title, Body: pr.Body,
		Known: existing.Fingerprints, Previous: state.Posted,
	})
	if err != nil {
		// Keep the old state so the next push retries this range.
		body := SummaryBody(SummaryInput{HeadSHA: pr.HeadSHA, State: state, Err: err})
		if uerr := p.UpsertSummary(ctx, existing.SummaryID, body); uerr != nil {
			log.ErrorContext(ctx, "could not report failure", "err", uerr)
		}
		return nil, fmt.Errorf("review: %w", err)
	}

	// An incremental diff can include lines that are not part of the PR diff
	// (for example after merging the base branch); GitHub rejects comments
	// on them, so keep only lines commentable in the full diff.
	res.Findings = onlyCommentable(res.Findings, full)

	comments := make([]Comment, len(res.Findings))
	for i, f := range res.Findings {
		comments[i] = Comment{Path: f.Path, Line: f.Line, Body: CommentBody(f)}
	}
	if len(comments) > 0 {
		body := fmt.Sprintf("reviewbot found %d new issue(s). Risk: %s (%d/100).", len(comments), res.RiskLevel, res.RiskScore)
		if err := p.CreateReview(ctx, pr.HeadSHA, body, comments); err != nil {
			return nil, fmt.Errorf("publish review: %w", err)
		}
	}

	newState := State{SHA: pr.HeadSHA, Posted: maps.Clone(state.Posted)}
	if newState.Posted == nil {
		newState.Posted = map[finding.Severity]int{}
	}
	for _, f := range res.Findings {
		newState.Posted[f.Severity]++
	}
	summary := SummaryBody(SummaryInput{
		Result: res, HeadSHA: pr.HeadSHA, Incremental: incremental, FromSHA: state.SHA, State: newState,
	})
	if err := p.UpsertSummary(ctx, existing.SummaryID, summary); err != nil {
		return nil, fmt.Errorf("publish summary: %w", err)
	}
	return &Outcome{Incremental: incremental, Result: res}, nil
}

func (r *Runner) loadConfig(ctx context.Context, p Platform, ref string) (config.Config, error) {
	raw, err := p.ConfigFile(ctx, ref)
	if err != nil {
		return config.Config{}, fmt.Errorf("load %s: %w", config.FileName, err)
	}
	cfg, err := config.Parse(raw)
	if err != nil {
		return config.Config{}, err
	}
	if r.Override != nil {
		r.Override(&cfg)
		// Re-validate: overrides may come from user input.
		if err := cfg.Validate(); err != nil {
			return config.Config{}, fmt.Errorf("override: %w", err)
		}
	}
	return cfg, nil
}

// incrementalFiles returns the files changed since lastSHA, restricted to
// files that are part of the PR.
func (r *Runner) incrementalFiles(ctx context.Context, p Platform, log *slog.Logger, lastSHA, head string, full []diff.File) ([]diff.File, bool) {
	text, err := p.Diff(ctx, lastSHA, head)
	if err != nil {
		log.InfoContext(ctx, "falling back to full review", "reason", err)
		return nil, false
	}
	inc, err := diff.ParseString(text)
	if err != nil {
		log.WarnContext(ctx, "falling back to full review", "reason", err)
		return nil, false
	}
	inPR := map[string]bool{}
	for i := range full {
		inPR[full[i].Path()] = true
	}
	var out []diff.File
	for _, f := range inc {
		if inPR[f.Path()] {
			out = append(out, f)
		}
	}
	return out, true
}

func onlyCommentable(fs []finding.Finding, full []diff.File) []finding.Finding {
	lines := map[string]map[int]bool{}
	for i := range full {
		lines[full[i].Path()] = full[i].CommentableLines()
	}
	out := fs[:0]
	for _, f := range fs {
		if lines[f.Path][f.Line] {
			out = append(out, f)
		}
	}
	return out
}
