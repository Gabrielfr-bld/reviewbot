// Package config loads and validates the per-repository .reviewbot.yaml.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
)

// FileName is where the reviewer looks for configuration in the repository.
const FileName = ".reviewbot.yaml"

// Config is the per-repository configuration. Zero values are replaced by
// Default() when loading, so a repository only writes what it changes.
type Config struct {
	// Provider selects the LLM backend ("anthropic", "mock").
	Provider string `yaml:"provider"`
	// Model is the provider's model ID.
	Model string `yaml:"model"`
	// Effort trades review depth for cost on models that support it
	// (low, medium, high, xhigh, max).
	Effort string `yaml:"effort"`
	// Language for comment text, e.g. "en" or "pt-BR".
	Language string `yaml:"language"`
	// MinSeverity drops findings below this level.
	MinSeverity finding.Severity `yaml:"min_severity"`
	// MaxComments caps inline comments per review; the most severe win.
	MaxComments int `yaml:"max_comments"`
	// Ignore lists path globs that are never reviewed.
	Ignore []string `yaml:"ignore"`
	// Rules are repository-specific checks added to the prompt.
	Rules []Rule `yaml:"rules"`
	// Chunk controls how the diff is split.
	Chunk ChunkConfig `yaml:"chunk"`
	// Concurrency is the number of chunks reviewed in parallel.
	Concurrency int `yaml:"concurrency"`

	ignore GlobSet
}

// Rule is a custom check described in natural language.
type Rule struct {
	ID          string           `yaml:"id"`
	Description string           `yaml:"description"`
	Paths       []string         `yaml:"paths"`
	Severity    finding.Severity `yaml:"severity"`

	paths GlobSet
}

// ChunkConfig controls diff splitting.
type ChunkConfig struct {
	MaxTokens int  `yaml:"max_tokens"`
	PackFiles bool `yaml:"pack_files"`
}

// DefaultIgnore skips files that are generated or not worth an LLM's time.
var DefaultIgnore = []string{
	"*.lock", "package-lock.json", "go.sum", "pnpm-lock.yaml",
	"vendor/", "node_modules/", "dist/", "build/",
	"*.min.js", "*.min.css", "*.map", "*.pb.go", "*_gen.go", "*.generated.*",
	"*.svg", "*.snap",
}

// Default returns the configuration used when the repository has no file.
func Default() Config {
	return Config{
		Provider:    "anthropic",
		Model:       "claude-opus-5-5",
		Effort:      "medium",
		Language:    "en",
		MinSeverity: finding.Low,
		MaxComments: 25,
		Ignore:      append([]string(nil), DefaultIgnore...),
		Chunk:       ChunkConfig{MaxTokens: 12000, PackFiles: true},
		Concurrency: 4,
	}
}

// Parse reads YAML over the defaults. Unknown keys are rejected so a typo such
// as "min_severty" fails loudly instead of being silently ignored.
func Parse(data []byte) (Config, error) {
	cfg := Default()
	userIgnore := []string(nil)

	if len(bytes.TrimSpace(data)) > 0 {
		var raw struct {
			Config       `yaml:",inline"`
			ExtendIgnore *bool `yaml:"extend_default_ignore"`
		}
		raw.Config = cfg
		raw.Ignore = nil
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&raw); err != nil && !errors.Is(err, io.EOF) {
			return Config{}, fmt.Errorf("parse %s: %w", FileName, err)
		}
		cfg = raw.Config
		userIgnore = raw.Ignore
		// By default user patterns are added to DefaultIgnore; set
		// extend_default_ignore: false to replace them.
		if raw.ExtendIgnore != nil && !*raw.ExtendIgnore {
			cfg.Ignore = userIgnore
		} else {
			cfg.Ignore = append(append([]string(nil), DefaultIgnore...), userIgnore...)
		}
	}

	if err := cfg.compile(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// MustDefault returns Default() ready to use (globs compiled).
func MustDefault() Config {
	cfg := Default()
	if err := cfg.compile(); err != nil {
		panic(err)
	}
	return cfg
}

// Validate checks the config and compiles its globs. Call it after changing
// a loaded config.
func (c *Config) Validate() error { return c.compile() }

var validEfforts = map[string]bool{"low": true, "medium": true, "high": true, "xhigh": true, "max": true}

func (c *Config) compile() error {
	var errs []error
	if c.Provider == "" {
		errs = append(errs, errors.New("provider is required"))
	}
	if c.Model == "" {
		errs = append(errs, errors.New("model is required"))
	}
	if c.Effort != "" && !validEfforts[c.Effort] {
		errs = append(errs, fmt.Errorf("effort %q must be one of low, medium, high, xhigh, max", c.Effort))
	}
	if !c.MinSeverity.Valid() {
		errs = append(errs, fmt.Errorf("min_severity %q must be one of %v", c.MinSeverity, finding.Severities))
	}
	if c.MaxComments < 1 {
		errs = append(errs, errors.New("max_comments must be at least 1"))
	}
	if c.Chunk.MaxTokens < 1000 {
		errs = append(errs, errors.New("chunk.max_tokens must be at least 1000"))
	}
	if c.Concurrency < 1 || c.Concurrency > 32 {
		errs = append(errs, errors.New("concurrency must be between 1 and 32"))
	}
	if strings.TrimSpace(c.Language) == "" {
		c.Language = "en"
	}

	ignore, err := CompileGlobs(c.Ignore)
	if err != nil {
		errs = append(errs, fmt.Errorf("ignore: %w", err))
	}
	c.ignore = ignore

	seen := map[string]bool{}
	for i := range c.Rules {
		r := &c.Rules[i]
		if r.ID == "" || r.Description == "" {
			errs = append(errs, fmt.Errorf("rules[%d]: id and description are required", i))
		}
		if seen[r.ID] {
			errs = append(errs, fmt.Errorf("rules[%d]: duplicate id %q", i, r.ID))
		}
		seen[r.ID] = true
		if r.Severity == "" {
			r.Severity = finding.Medium
		}
		if !r.Severity.Valid() {
			errs = append(errs, fmt.Errorf("rules[%d]: invalid severity %q", i, r.Severity))
		}
		if len(r.Paths) == 0 {
			r.Paths = []string{"**"}
		}
		if r.paths, err = CompileGlobs(r.Paths); err != nil {
			errs = append(errs, fmt.Errorf("rules[%d].paths: %w", i, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid %s: %w", FileName, errors.Join(errs...))
	}
	return nil
}

// Ignored reports whether path must not be reviewed.
func (c *Config) Ignored(path string) bool { return c.ignore.Match(path) }

// RulesFor returns the custom rules that apply to any of the given paths.
func (c *Config) RulesFor(paths []string) []Rule {
	var out []Rule
	for _, r := range c.Rules {
		for _, p := range paths {
			if r.paths.Match(p) {
				out = append(out, r)
				break
			}
		}
	}
	return out
}
