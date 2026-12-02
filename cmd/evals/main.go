// Command evals runs the reviewer on evals/dataset and reports precision,
// recall, latency and cost. With the anthropic provider it makes real API
// calls and costs money: the cost of the last run is printed at the end.
//
//	go run ./cmd/evals -model claude-opus-5-5 -runs 3
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Gabrielfr-bld/reviewbot/internal/config"
	"github.com/Gabrielfr-bld/reviewbot/internal/evals"
	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
	"github.com/Gabrielfr-bld/reviewbot/internal/llm"
	"github.com/Gabrielfr-bld/reviewbot/internal/logging"
	"github.com/Gabrielfr-bld/reviewbot/internal/review"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "evals:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		dataset   = flag.String("dataset", "evals/dataset", "directory with one folder per case")
		outDir    = flag.String("out", "evals/results", "where to write the JSON report (empty to skip)")
		provider  = flag.String("provider", "anthropic", "anthropic or mock")
		model     = flag.String("model", config.Default().Model, "model ID")
		effort    = flag.String("effort", config.Default().Effort, "low, medium, high, xhigh or max")
		minSev    = flag.String("min-severity", "low", "ignore findings below this severity")
		runs      = flag.Int("runs", 1, "times to run every case (shows variance)")
		parallel  = flag.Int("parallel", 4, "cases reviewed at the same time")
		tolerance = flag.Int("tolerance", 2, "lines of slack when matching a finding to a known bug")
		only      = flag.String("case", "", "regexp: run only matching cases")
		logLevel  = flag.String("log-level", "warn", "debug, info, warn or error")
	)
	flag.Parse()
	log := logging.New(os.Stderr, "text", *logLevel)

	cases, err := evals.LoadDataset(*dataset)
	if err != nil {
		return err
	}
	if *only != "" {
		re, err := regexp.Compile(*only)
		if err != nil {
			return err
		}
		var kept []evals.Case
		for _, c := range cases {
			if re.MatchString(c.Name) {
				kept = append(kept, c)
			}
		}
		cases = kept
	}
	if *provider == "anthropic" && os.Getenv("ANTHROPIC_API_KEY") == "" {
		return fmt.Errorf("ANTHROPIC_API_KEY is not set (or use -provider mock)")
	}

	cfg := config.MustDefault()
	cfg.Provider, cfg.Model, cfg.Effort = *provider, *model, *effort
	cfg.MinSeverity = finding.Severity(strings.ToLower(*minSev))
	cfg.MaxComments = 100
	if err := cfg.Validate(); err != nil {
		return err
	}

	p, err := llm.NewProvider(*provider, llm.FactoryOptions{
		AnthropicAPIKey: os.Getenv("ANTHROPIC_API_KEY"),
		Timeout:         5 * time.Minute,
	})
	if err != nil {
		return err
	}
	eng := &review.Engine{Provider: p, Logger: log}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	fmt.Fprintf(os.Stderr, "running %d case(s) x %d run(s) on %s/%s...\n", len(cases), *runs, *provider, *model)
	rep, err := evals.Run(ctx, eng, cases, evals.Options{Config: cfg, Runs: *runs, Parallel: *parallel, Tolerance: *tolerance})
	if err != nil {
		return err
	}
	fmt.Println(rep.Markdown())

	if *outDir != "" {
		name := fmt.Sprintf("%s_%s.json", rep.StartedAt.Format("20060102-150405"), strings.ReplaceAll(*model, "/", "_"))
		path := filepath.Join(*outDir, name)
		data, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "report: %s\n", path)
	}
	fmt.Fprintf(os.Stderr, "total estimated cost: $%.4f\n", rep.Summary.CostUSD)
	return nil
}
