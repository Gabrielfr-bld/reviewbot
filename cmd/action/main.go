// Command action runs reviewbot as a GitHub Action step on a pull_request
// event. It reuses the same review core as the GitHub App; only the way it
// authenticates (GITHUB_TOKEN) and receives the event (GITHUB_EVENT_PATH)
// differ.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Gabrielfr-bld/reviewbot/internal/config"
	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
	"github.com/Gabrielfr-bld/reviewbot/internal/github"
	"github.com/Gabrielfr-bld/reviewbot/internal/llm"
	"github.com/Gabrielfr-bld/reviewbot/internal/logging"
	"github.com/Gabrielfr-bld/reviewbot/internal/review"
)

func main() {
	log := logging.New(os.Stderr, envOr("INPUT_LOG_FORMAT", "text"), os.Getenv("INPUT_LOG_LEVEL"))
	slog.SetDefault(log)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, log, os.Getenv)
	stop()
	if err != nil {
		// ::error:: makes the message show up in the Actions UI.
		_, _ = fmt.Fprintf(os.Stdout, "::error::%s\n", strings.ReplaceAll(err.Error(), "\n", "%0A"))
		os.Exit(1)
	}
}

func run(ctx context.Context, log *slog.Logger, getenv func(string) string) error {
	in := readInputs(getenv)
	if err := in.validate(); err != nil {
		return err
	}
	payload, err := os.ReadFile(getenv("GITHUB_EVENT_PATH"))
	if err != nil {
		return fmt.Errorf("read event: %w", err)
	}
	ev, err := github.ParsePullRequestEvent(payload)
	if err != nil {
		return fmt.Errorf("this action runs on pull_request events: %w", err)
	}
	if ev.PullRequest.Draft {
		log.Info("draft pull request, skipping")
		return nil
	}
	owner, repo := ev.Repo()

	providers := map[string]llm.Provider{}
	for _, name := range []string{"anthropic", "mock"} {
		p, err := llm.NewProvider(name, llm.FactoryOptions{AnthropicAPIKey: in.anthropicKey, Timeout: 5 * time.Minute})
		if err != nil {
			return err
		}
		providers[name] = p
	}
	runner := &review.Runner{
		Engine:   &review.Engine{Providers: providers, Logger: log},
		Logger:   log,
		Override: in.override,
	}
	platform := &github.PullRequest{
		Client: &github.Client{
			BaseURL:   envOr2(getenv, "GITHUB_API_URL", github.DefaultBaseURL),
			HTTP:      &http.Client{Timeout: 60 * time.Second},
			Auth:      github.StaticToken(in.githubToken),
			UserAgent: "reviewbot-action",
		},
		Owner: owner, Repo: repo, Number: ev.Number,
		BotLogin: in.botLogin,
		Logger:   log,
	}

	ctx, cancel := context.WithTimeout(ctx, in.timeout)
	defer cancel()
	out, err := runner.Run(ctx, platform)
	if err != nil {
		return err
	}
	if out.Skipped {
		log.Info("nothing to review", "reason", out.Reason)
		return nil
	}
	res := out.Result
	log.Info("review published", "findings", len(res.Findings), "risk", res.RiskScore, "cost_usd", res.CostUSD)

	if err := writeOutputs(getenv("GITHUB_OUTPUT"), res); err != nil {
		log.Warn("could not write outputs", "err", err)
	}
	if err := appendFile(getenv("GITHUB_STEP_SUMMARY"), stepSummary(res)); err != nil {
		log.Warn("could not write step summary", "err", err)
	}
	if in.failOn != "" && worstSeverity(res.Findings).AtLeast(in.failOn) {
		return fmt.Errorf("found issues at or above %q severity", in.failOn)
	}
	return nil
}

type inputs struct {
	anthropicKey string
	githubToken  string
	botLogin     string
	timeout      time.Duration
	failOn       finding.Severity

	provider, model, effort, language string
	minSeverity                       string
	maxComments                       int
}

// readInputs reads action inputs, which the runner exposes as INPUT_<NAME>.
func readInputs(getenv func(string) string) inputs {
	in := inputs{
		anthropicKey: getenv("INPUT_ANTHROPIC_API_KEY"),
		githubToken:  envOr2(getenv, "INPUT_GITHUB_TOKEN", getenv("GITHUB_TOKEN")),
		botLogin:     envOr2(getenv, "INPUT_BOT_LOGIN", "github-actions[bot]"),
		timeout:      10 * time.Minute,
		provider:     strings.TrimSpace(getenv("INPUT_PROVIDER")),
		model:        strings.TrimSpace(getenv("INPUT_MODEL")),
		effort:       strings.TrimSpace(getenv("INPUT_EFFORT")),
		language:     strings.TrimSpace(getenv("INPUT_LANGUAGE")),
		minSeverity:  strings.TrimSpace(getenv("INPUT_MIN_SEVERITY")),
	}
	if in.anthropicKey == "" {
		in.anthropicKey = getenv("ANTHROPIC_API_KEY")
	}
	if n, err := strconv.Atoi(getenv("INPUT_MAX_COMMENTS")); err == nil {
		in.maxComments = n
	}
	if d, err := time.ParseDuration(getenv("INPUT_TIMEOUT")); err == nil && d > 0 {
		in.timeout = d
	}
	if s := strings.TrimSpace(getenv("INPUT_FAIL_ON")); s != "" && s != "none" {
		in.failOn = finding.Severity(strings.ToLower(s))
	}
	return in
}

func (in inputs) validate() error {
	var errs []error
	if in.githubToken == "" {
		errs = append(errs, errors.New("github_token is empty"))
	}
	if in.anthropicKey == "" && in.provider != "mock" {
		errs = append(errs, errors.New("anthropic_api_key is empty: add it as a repository secret"))
	}
	if in.failOn != "" && !in.failOn.Valid() {
		errs = append(errs, fmt.Errorf("fail_on %q must be none or one of %v", in.failOn, finding.Severities))
	}
	return errors.Join(errs...)
}

// override applies non-empty inputs on top of .reviewbot.yaml, so a workflow
// can pin the model or language without a config file.
func (in inputs) override(c *config.Config) {
	if in.provider != "" {
		c.Provider = in.provider
	}
	if in.model != "" {
		c.Model = in.model
	}
	if in.effort != "" {
		c.Effort = in.effort
	}
	if in.language != "" {
		c.Language = in.language
	}
	if in.minSeverity != "" {
		c.MinSeverity = finding.Severity(strings.ToLower(in.minSeverity))
	}
	if in.maxComments > 0 {
		c.MaxComments = in.maxComments
	}
}

func worstSeverity(fs []finding.Finding) finding.Severity {
	worst := finding.Severity("")
	for _, f := range fs {
		if f.Severity.Rank() > worst.Rank() {
			worst = f.Severity
		}
	}
	return worst
}

func writeOutputs(path string, r *review.Result) error {
	return appendFile(path, fmt.Sprintf("risk_score=%d\nrisk_level=%s\nfindings=%d\ncost_usd=%.6f\n",
		r.RiskScore, r.RiskLevel, len(r.Findings), r.CostUSD))
}

func stepSummary(r *review.Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### reviewbot\n\n| Risk | Findings | Tokens in/out | Est. cost |\n|---|---|---|---|\n")
	fmt.Fprintf(&b, "| %s (%d/100) | %d | %d / %d | $%.4f |\n",
		r.RiskLevel, r.RiskScore, len(r.Findings), r.Usage.InputTokens+r.Usage.CacheReadTokens+r.Usage.CacheWriteTokens, r.Usage.OutputTokens, r.CostUSD)
	return b.String()
}

func appendFile(path, content string) error {
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // path set by the Actions runner
	if err != nil {
		return err
	}
	_, werr := io.WriteString(f, content)
	return errors.Join(werr, f.Close())
}

func envOr(key, def string) string { return envOr2(os.Getenv, key, def) }

func envOr2(getenv func(string) string, key, def string) string {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return def
}
