// Package finding holds the domain types shared by the config, LLM and review
// packages. It has no dependencies so any package can import it without
// creating cycles.
package finding

import (
	"fmt"
	"strings"
)

// Severity ranks how much a finding matters.
type Severity string

// Severities, from least to most severe.
const (
	Info     Severity = "info"
	Low      Severity = "low"
	Medium   Severity = "medium"
	High     Severity = "high"
	Critical Severity = "critical"
)

// Severities lists every valid severity in ascending order.
var Severities = []Severity{Info, Low, Medium, High, Critical}

// Rank orders severities; unknown values rank below Info.
func (s Severity) Rank() int {
	for i, v := range Severities {
		if v == s {
			return i
		}
	}
	return -1
}

// Valid reports whether s is a known severity.
func (s Severity) Valid() bool { return s.Rank() >= 0 }

// AtLeast reports whether s is as severe as min.
func (s Severity) AtLeast(minimum Severity) bool { return s.Rank() >= minimum.Rank() }

// ParseSeverity accepts any case and surrounding spaces.
func ParseSeverity(s string) (Severity, error) {
	v := Severity(strings.ToLower(strings.TrimSpace(s)))
	if !v.Valid() {
		return "", fmt.Errorf("unknown severity %q (want one of %v)", s, Severities)
	}
	return v, nil
}

// Category groups findings by the kind of problem.
type Category string

// Categories the reviewer reports.
const (
	Bug         Category = "bug"
	Security    Category = "security"
	Performance Category = "performance"
	Readability Category = "readability"
	Testing     Category = "testing"
)

// Categories lists every valid category.
var Categories = []Category{Bug, Security, Performance, Readability, Testing}

// Valid reports whether c is a known category.
func (c Category) Valid() bool {
	for _, v := range Categories {
		if v == c {
			return true
		}
	}
	return false
}

// Finding is one review comment anchored to a line of the new file.
type Finding struct {
	Path       string   `json:"file"`
	Line       int      `json:"line"`
	Severity   Severity `json:"severity"`
	Category   Category `json:"category"`
	Message    string   `json:"message"`
	Suggestion string   `json:"suggestion,omitempty"`
	// RuleID is set when the finding comes from a custom rule in the
	// repository's .reviewbot.yaml.
	RuleID string `json:"rule_id,omitempty"`
	// Fingerprint identifies the finding across pushes; set by the review
	// engine, never by the model.
	Fingerprint string `json:"-"`
}
