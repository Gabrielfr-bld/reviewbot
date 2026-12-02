package review

import (
	"fmt"
	"strings"

	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
)

var severityIcon = map[finding.Severity]string{
	finding.Critical: "🛑",
	finding.High:     "🔴",
	finding.Medium:   "🟠",
	finding.Low:      "🟡",
	finding.Info:     "🔵",
}

var riskIcon = map[RiskLevel]string{
	RiskLow: "🟢", RiskMedium: "🟡", RiskHigh: "🟠", RiskCritical: "🔴",
}

// CommentBody renders one inline comment, ending with its fingerprint marker.
func CommentBody(f finding.Finding) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s **%s** · %s", severityIcon[f.Severity], title(string(f.Severity)), f.Category)
	if f.RuleID != "" {
		fmt.Fprintf(&b, " · rule `%s`", f.RuleID)
	}
	fmt.Fprintf(&b, "\n\n%s\n", strings.TrimSpace(f.Message))
	if s := strings.TrimSpace(f.Suggestion); s != "" {
		if looksLikeCode(s) {
			fmt.Fprintf(&b, "\n**Suggestion:**\n```\n%s\n```\n", s)
		} else {
			fmt.Fprintf(&b, "\n**Suggestion:** %s\n", s)
		}
	}
	b.WriteString("\n" + FingerprintMarker(f.Fingerprint))
	return b.String()
}

// SummaryInput is what the summary comment shows.
type SummaryInput struct {
	Result      *Result
	HeadSHA     string
	Incremental bool
	FromSHA     string
	State       State
	// Err is set when the review failed entirely.
	Err error
}

// SummaryBody renders the summary comment, including the state marker.
func SummaryBody(in SummaryInput) string {
	var b strings.Builder
	r := in.Result
	if in.Err != nil || r == nil {
		fmt.Fprintf(&b, "## 🤖 reviewbot\n\n⚠️ The review of `%s` failed and will be retried on the next push.\n\n", short(in.HeadSHA))
		if in.Err != nil {
			fmt.Fprintf(&b, "<details><summary>Error</summary>\n\n```\n%s\n```\n</details>\n", truncateText(in.Err.Error(), 1500))
		}
		b.WriteString("\n" + summaryMarker + "\n" + EncodeState(in.State))
		return b.String()
	}

	fmt.Fprintf(&b, "## 🤖 reviewbot · Risk: %s %s (%d/100)\n\n", riskIcon[r.RiskLevel], title(string(r.RiskLevel)), r.RiskScore)
	if in.Incremental {
		fmt.Fprintf(&b, "Incremental review of `%s..%s`.\n\n", short(in.FromSHA), short(in.HeadSHA))
	} else {
		fmt.Fprintf(&b, "Reviewed `%s`.\n\n", short(in.HeadSHA))
	}

	if len(r.Summaries) > 0 {
		b.WriteString("### What changed\n")
		for _, s := range r.Summaries {
			fmt.Fprintf(&b, "- %s\n", strings.TrimSpace(s))
		}
		b.WriteString("\n")
	}

	counts := map[finding.Severity]int{}
	for _, f := range r.Findings {
		counts[f.Severity]++
	}
	if len(r.Findings) == 0 {
		b.WriteString("No new issues found in this push. ✅\n\n")
	} else {
		b.WriteString("### New findings\n| Severity | Count |\n|---|---|\n")
		for i := len(finding.Severities) - 1; i >= 0; i-- {
			s := finding.Severities[i]
			if counts[s] > 0 {
				fmt.Fprintf(&b, "| %s %s | %d |\n", severityIcon[s], title(string(s)), counts[s])
			}
		}
		b.WriteString("\n")
	}
	var notes []string
	if r.Duplicates > 0 {
		notes = append(notes, fmt.Sprintf("%d finding(s) already reported earlier were not repeated", r.Duplicates))
	}
	if r.Overflow > 0 {
		notes = append(notes, fmt.Sprintf("%d lower-priority finding(s) were left out by `max_comments`", r.Overflow))
	}
	if r.ChunksFailed > 0 {
		notes = append(notes, fmt.Sprintf("⚠️ %d of %d diff part(s) could not be reviewed", r.ChunksFailed, r.ChunksTotal))
	}
	for _, n := range notes {
		fmt.Fprintf(&b, "> %s\n", n)
	}
	if len(notes) > 0 {
		b.WriteString("\n")
	}

	fmt.Fprintf(&b, "<details><summary>Details</summary>\n\n")
	fmt.Fprintf(&b, "- Files reviewed: %d, skipped: %d\n", len(r.FilesReviewed), len(r.FilesSkipped))
	fmt.Fprintf(&b, "- Model: %s · %d call(s) · %d diff part(s)\n", strings.Join(r.Models, ", "), r.Usage.Calls, r.ChunksTotal)
	fmt.Fprintf(&b, "- Tokens: %d in (%d from cache) · %d out · est. cost $%.4f\n",
		r.Usage.InputTokens+r.Usage.CacheReadTokens+r.Usage.CacheWriteTokens, r.Usage.CacheReadTokens, r.Usage.OutputTokens, r.CostUSD)
	b.WriteString("\n</details>\n\n")
	b.WriteString(summaryMarker + "\n" + EncodeState(in.State))
	return b.String()
}

func looksLikeCode(s string) bool {
	return strings.Contains(s, "\n") || strings.ContainsAny(s, "{};=()") && !strings.HasSuffix(s, ".")
}

func title(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
