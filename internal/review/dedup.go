package review

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/Gabrielfr-bld/reviewbot/internal/diff"
	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
)

// Fingerprint identifies a finding independently of where its line ends up
// and of how the model words it:
//
//	sha256(path, category, rule, normalised content of the commented line)
//
// Line numbers are left out because a push above the line shifts it, and the
// message is left out because the model rephrases the same issue on every run.
// The trade-off: two different problems of the same category on the very same
// line collapse into one comment, which is acceptable for a reviewer.
func Fingerprint(f finding.Finding, lineContent string) string {
	h := sha256.New()
	for _, part := range []string{f.Path, string(f.Category), f.RuleID, normaliseLine(lineContent)} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

var spaces = regexp.MustCompile(`\s+`)

func normaliseLine(s string) string {
	return spaces.ReplaceAllString(strings.TrimSpace(s), " ")
}

// lineIndex maps path -> new-file line number -> content for the diff.
func lineIndex(files []diff.File) map[string]map[int]string {
	idx := map[string]map[int]string{}
	for i := range files {
		f := &files[i]
		m := map[int]string{}
		for _, h := range f.Hunks {
			for _, l := range h.Lines {
				if l.Kind != diff.Deleted {
					m[l.NewNum] = l.Content
				}
			}
		}
		idx[f.Path()] = m
	}
	return idx
}

// Hidden markers carry state inside GitHub comments, so the reviewer needs no
// database: everything it must remember lives on the pull request itself.
const (
	markerPrefix  = "<!-- reviewbot:fp="
	summaryMarker = "<!-- reviewbot:summary -->"
	statePrefix   = "<!-- reviewbot:state "
	markerSuffix  = " -->"
)

var fpMarker = regexp.MustCompile(`<!-- reviewbot:fp=([0-9a-f]{16}) -->`)

// FingerprintMarker is appended to every inline comment.
func FingerprintMarker(fp string) string { return markerPrefix + fp + markerSuffix }

// ParseFingerprint extracts the fingerprint from a comment body.
func ParseFingerprint(body string) (string, bool) {
	m := fpMarker.FindStringSubmatch(body)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// IsSummary reports whether a comment is the reviewer's summary comment.
func IsSummary(body string) bool { return strings.Contains(body, summaryMarker) }

// State is remembered between pushes in the summary comment.
type State struct {
	// SHA is the head commit that was last reviewed.
	SHA string `json:"sha"`
	// Posted counts the findings published so far, by severity, so the risk
	// score covers the whole PR and not only the latest push.
	Posted map[finding.Severity]int `json:"posted,omitempty"`
}

// EncodeState renders the state marker.
func EncodeState(s State) string {
	b, _ := json.Marshal(s)
	return statePrefix + string(b) + markerSuffix
}

// DecodeState reads the state marker from a summary body.
func DecodeState(body string) (State, error) {
	i := strings.Index(body, statePrefix)
	if i < 0 {
		return State{}, fmt.Errorf("no state marker")
	}
	rest := body[i+len(statePrefix):]
	j := strings.Index(rest, markerSuffix)
	if j < 0 {
		return State{}, fmt.Errorf("unterminated state marker")
	}
	var s State
	if err := json.Unmarshal([]byte(rest[:j]), &s); err != nil {
		return State{}, fmt.Errorf("decode state: %w", err)
	}
	return s, nil
}
