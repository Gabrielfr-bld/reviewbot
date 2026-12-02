package config

import (
	"strings"
	"testing"

	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
)

func TestGlob(t *testing.T) {
	tests := []struct {
		pattern string
		path    string
		want    bool
	}{
		{"*.lock", "yarn.lock", true},
		{"*.lock", "web/app/yarn.lock", true},
		{"*.lock", "lock.go", false},
		{"vendor/", "vendor/github.com/x/y.go", true},
		{"vendor/", "internal/vendor/z.go", true},
		{"vendor/", "vendored.go", false},
		{"docs/*.md", "docs/a.md", true},
		{"docs/*.md", "docs/sub/a.md", false},
		{"docs/**/*.md", "docs/sub/deep/a.md", true},
		{"docs/**/*.md", "docs/a.md", true},
		{"**/*_test.go", "a/b/c_test.go", true},
		{"**/*_test.go", "c_test.go", true},
		{"/cmd/**", "cmd/server/main.go", true},
		{"file?.txt", "file1.txt", true},
		{"file?.txt", "file10.txt", false},
		{"a+b.txt", "a+b.txt", true},
		{"**", "anything/at/all", true},
	}
	for _, tt := range tests {
		t.Run(tt.pattern+" "+tt.path, func(t *testing.T) {
			g, err := CompileGlob(tt.pattern)
			if err != nil {
				t.Fatal(err)
			}
			if got := g.Match(tt.path); got != tt.want {
				t.Errorf("Match(%q, %q) = %v, want %v", tt.pattern, tt.path, got, tt.want)
			}
		})
	}
}

func TestParseDefaults(t *testing.T) {
	for _, input := range []string{"", "   \n", "# only a comment\n"} {
		cfg, err := Parse([]byte(input))
		if err != nil {
			t.Fatalf("Parse(%q): %v", input, err)
		}
		if cfg.Model != Default().Model || cfg.MinSeverity != finding.Low {
			t.Errorf("Parse(%q) did not apply defaults: %+v", input, cfg)
		}
		if !cfg.Ignored("go.sum") || cfg.Ignored("main.go") {
			t.Error("default ignore list not applied")
		}
	}
}

func TestParseFull(t *testing.T) {
	cfg, err := Parse([]byte(`
model: claude-sonnet-5-5
effort: high
language: pt-BR
min_severity: medium
max_comments: 10
ignore:
  - "migrations/"
rules:
  - id: no-println
    description: Use slog instead of fmt.Println
    paths: ["**/*.go"]
    severity: low
  - id: sql-params
    description: Queries must use bind parameters
chunk:
  max_tokens: 6000
  pack_files: false
concurrency: 8
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "claude-sonnet-5-5" || cfg.Effort != "high" || cfg.Language != "pt-BR" {
		t.Errorf("scalar fields not read: %+v", cfg)
	}
	if cfg.MinSeverity != finding.Medium || cfg.MaxComments != 10 || cfg.Concurrency != 8 {
		t.Errorf("numeric fields not read: %+v", cfg)
	}
	if cfg.Chunk.MaxTokens != 6000 || cfg.Chunk.PackFiles {
		t.Errorf("chunk not read: %+v", cfg.Chunk)
	}
	if cfg.Provider != "anthropic" {
		t.Errorf("provider default lost: %q", cfg.Provider)
	}
	// User ignore extends the defaults.
	if !cfg.Ignored("db/migrations/001.sql") || !cfg.Ignored("go.sum") {
		t.Error("ignore list should contain user and default patterns")
	}

	rules := cfg.RulesFor([]string{"main.go"})
	if len(rules) != 2 {
		t.Fatalf("RulesFor(main.go) = %d rules, want 2", len(rules))
	}
	if rules[1].Severity != finding.Medium {
		t.Errorf("rule severity default = %q, want medium", rules[1].Severity)
	}
	if got := cfg.RulesFor([]string{"web/app.ts"}); len(got) != 1 || got[0].ID != "sql-params" {
		t.Errorf("RulesFor(app.ts) = %+v, want only sql-params", got)
	}
}

func TestParseReplaceIgnore(t *testing.T) {
	cfg, err := Parse([]byte("extend_default_ignore: false\nignore: [\"*.txt\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Ignored("go.sum") || !cfg.Ignored("notes.txt") {
		t.Errorf("ignore = %v, want only *.txt", cfg.Ignore)
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name, input, wantErr string
	}{
		{"unknown key", "min_severty: high\n", "min_severty"},
		{"bad severity", "min_severity: urgent\n", "min_severity"},
		{"bad effort", "effort: turbo\n", "effort"},
		{"bad concurrency", "concurrency: 0\n", "concurrency"},
		{"small chunk", "chunk: {max_tokens: 10}\n", "max_tokens"},
		{"rule without id", "rules: [{description: x}]\n", "id and description"},
		{"duplicate rule", "rules: [{id: a, description: x}, {id: a, description: y}]\n", "duplicate"},
		{"invalid yaml", "model: [\n", "parse"},
		{"multiple errors joined", "max_comments: 0\nconcurrency: 99\n", "concurrency"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.input))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Parse() error = %v, want it to mention %q", err, tt.wantErr)
			}
		})
	}
}
