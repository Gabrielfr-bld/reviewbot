package config

import (
	"fmt"
	"regexp"
	"strings"
)

// Glob matches slash-separated paths with gitignore-like patterns. A single
// star matches any run of characters except a slash, a question mark matches
// one character except a slash, a double star matches across directories and
// "**/" matches zero or more directories.
//
// A pattern without '/' matches the base name at any depth ("*.lock" matches
// "web/yarn.lock"), and a trailing '/' matches everything under a directory.
type Glob struct {
	pattern string
	re      *regexp.Regexp
}

// CompileGlob compiles a pattern.
func CompileGlob(pattern string) (Glob, error) {
	p := strings.TrimSpace(pattern)
	if p == "" {
		return Glob{}, fmt.Errorf("empty glob")
	}
	p = strings.TrimPrefix(p, "/")
	if strings.HasSuffix(p, "/") {
		p += "**"
	}
	if !strings.Contains(strings.TrimSuffix(p, "/**"), "/") {
		p = "**/" + p
	}

	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '*' && i+1 < len(p) && p[i+1] == '*':
			if i+2 < len(p) && p[i+2] == '/' {
				b.WriteString("(?:.*/)?")
				i += 2
			} else {
				b.WriteString(".*")
				i++
			}
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return Glob{}, fmt.Errorf("glob %q: %w", pattern, err)
	}
	return Glob{pattern: pattern, re: re}, nil
}

// Match reports whether path matches the glob.
func (g Glob) Match(path string) bool {
	return g.re != nil && g.re.MatchString(strings.TrimPrefix(path, "/"))
}

// String returns the original pattern.
func (g Glob) String() string { return g.pattern }

// GlobSet matches a path against any of several globs.
type GlobSet []Glob

// CompileGlobs compiles every pattern.
func CompileGlobs(patterns []string) (GlobSet, error) {
	set := make(GlobSet, 0, len(patterns))
	for _, p := range patterns {
		g, err := CompileGlob(p)
		if err != nil {
			return nil, err
		}
		set = append(set, g)
	}
	return set, nil
}

// Match reports whether any glob matches path.
func (s GlobSet) Match(path string) bool {
	for _, g := range s {
		if g.Match(path) {
			return true
		}
	}
	return false
}
