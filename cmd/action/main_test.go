package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Gabrielfr-bld/reviewbot/internal/config"
	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
	"github.com/Gabrielfr-bld/reviewbot/internal/review"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestReadInputsAndOverride(t *testing.T) {
	in := readInputs(env(map[string]string{
		"INPUT_ANTHROPIC_API_KEY": "sk-test",
		"GITHUB_TOKEN":            "ghs_x",
		"INPUT_MODEL":             "claude-sonnet-5-5",
		"INPUT_LANGUAGE":          "pt-BR",
		"INPUT_MIN_SEVERITY":      "HIGH",
		"INPUT_MAX_COMMENTS":      "5",
		"INPUT_TIMEOUT":           "2m",
		"INPUT_FAIL_ON":           "critical",
	}))
	if err := in.validate(); err != nil {
		t.Fatal(err)
	}
	if in.githubToken != "ghs_x" || in.botLogin != "github-actions[bot]" || in.timeout != 2*time.Minute || in.failOn != finding.Critical {
		t.Errorf("inputs = %+v", in)
	}

	cfg := config.MustDefault()
	in.override(&cfg)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "claude-sonnet-5-5" || cfg.Language != "pt-BR" || cfg.MinSeverity != finding.High || cfg.MaxComments != 5 {
		t.Errorf("config = %+v", cfg)
	}
	if cfg.Effort != "medium" {
		t.Error("empty inputs must not override the config")
	}
}

func TestValidateInputs(t *testing.T) {
	in := readInputs(env(map[string]string{"INPUT_FAIL_ON": "sometimes"}))
	err := in.validate()
	for _, want := range []string{"github_token", "anthropic_api_key", "fail_on"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to mention %s", err, want)
		}
	}
	mock := readInputs(env(map[string]string{"GITHUB_TOKEN": "t", "INPUT_PROVIDER": "mock", "INPUT_FAIL_ON": "none"}))
	if err := mock.validate(); err != nil || mock.failOn != "" {
		t.Errorf("mock provider needs no key: %v", err)
	}
}

func TestOutputs(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	res := &review.Result{RiskScore: 41, RiskLevel: review.RiskMedium, CostUSD: 0.0123,
		Findings: []finding.Finding{{Severity: finding.High}, {Severity: finding.Low}}}
	if err := writeOutputs(out, res); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(out)
	for _, want := range []string{"risk_score=41", "risk_level=medium", "findings=2", "cost_usd=0.012300"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("outputs lack %q: %s", want, data)
		}
	}
	if worstSeverity(res.Findings) != finding.High {
		t.Error("worstSeverity")
	}
	if !strings.Contains(stepSummary(res), "| medium (41/100) | 2 |") {
		t.Errorf("summary = %s", stepSummary(res))
	}
	if err := appendFile("", "x"); err != nil {
		t.Error("empty path should be a no-op")
	}
}

func TestRunRejectsNonPullRequestEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "event.json")
	if err := os.WriteFile(path, []byte(`{"ref":"refs/heads/main"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := run(context.Background(), log, env(map[string]string{
		"GITHUB_TOKEN": "t", "INPUT_ANTHROPIC_API_KEY": "k", "GITHUB_EVENT_PATH": path,
	}))
	if err == nil || !strings.Contains(err.Error(), "pull_request") {
		t.Errorf("err = %v", err)
	}
}
