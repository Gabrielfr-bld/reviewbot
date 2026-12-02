package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
)

// ChunkResult is what the model returns for one chunk.
type ChunkResult struct {
	// Summary is a short description of the reviewed changes.
	Summary  string            `json:"summary"`
	Findings []finding.Finding `json:"findings"`
}

// ResultSchema is the JSON Schema for ChunkResult. Every property is
// required and additionalProperties is false, as constrained decoding
// requires; optional text fields are sent as empty strings.
func ResultSchema() map[string]any {
	severities := make([]any, len(finding.Severities))
	for i, s := range finding.Severities {
		severities[i] = string(s)
	}
	categories := make([]any, len(finding.Categories))
	for i, c := range finding.Categories {
		categories[i] = string(c)
	}
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"summary": str("Two or three sentences describing what the changes do."),
			"findings": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"file":       str("Path exactly as written after ### in the diff."),
						"line":       map[string]any{"type": "integer", "description": "Line number from the left column of the diff. Must be an added (+) or context line."},
						"severity":   map[string]any{"type": "string", "enum": severities},
						"category":   map[string]any{"type": "string", "enum": categories},
						"message":    str("What is wrong and why it matters."),
						"suggestion": str("Concrete fix, as replacement code when possible. Empty string if none."),
						"rule_id":    str("ID of the custom rule this finding enforces. Empty string if none."),
					},
					"required":             []any{"file", "line", "severity", "category", "message", "suggestion", "rule_id"},
					"additionalProperties": false,
				},
			},
		},
		"required":             []any{"summary", "findings"},
		"additionalProperties": false,
	}
}

// ValidateFunc checks a finding against the chunk it came from (file present,
// line commentable). It returns nil when the finding is acceptable.
type ValidateFunc func(finding.Finding) error

// ParseResult decodes and validates a model answer. It returns the findings
// that passed validation and an error describing every problem, which can be
// sent back to the model as repair feedback. A nil error means the answer was
// fully valid.
func ParseResult(text string, validate ValidateFunc) (ChunkResult, error) {
	var res ChunkResult
	raw := extractJSON(text)
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil {
		return ChunkResult{}, fmt.Errorf("answer is not valid JSON for the schema: %w", err)
	}

	var problems []error
	valid := res.Findings[:0]
	for i, f := range res.Findings {
		f.Severity = finding.Severity(strings.ToLower(strings.TrimSpace(string(f.Severity))))
		f.Category = finding.Category(strings.ToLower(strings.TrimSpace(string(f.Category))))
		f.Message = strings.TrimSpace(f.Message)
		var err error
		switch {
		case f.Path == "":
			err = errors.New("file is empty")
		case f.Line < 1:
			err = fmt.Errorf("line %d is not a positive line number", f.Line)
		case !f.Severity.Valid():
			err = fmt.Errorf("severity %q is not one of %v", f.Severity, finding.Severities)
		case !f.Category.Valid():
			err = fmt.Errorf("category %q is not one of %v", f.Category, finding.Categories)
		case f.Message == "":
			err = errors.New("message is empty")
		case validate != nil:
			err = validate(f)
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("findings[%d] (%s:%d): %w", i, f.Path, f.Line, err))
			continue
		}
		valid = append(valid, f)
	}
	res.Findings = valid
	return res, errors.Join(problems...)
}

// extractJSON tolerates providers without constrained decoding that wrap the
// answer in a Markdown fence or add a sentence around it.
func extractJSON(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:]
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	}
	start, end := strings.IndexByte(s, '{'), strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}
