package review

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
	"github.com/Gabrielfr-bld/reviewbot/internal/llm"
)

// fakePlatform is an in-memory code host.
type fakePlatform struct {
	pr        PullRequest
	diffs     map[string]string // "base..head" -> diff
	configs   map[string]string // ref -> yaml
	comments  []Comment
	reviews   int
	summaryID int64
	summary   string
	configRef string
}

func (f *fakePlatform) PullRequest(context.Context) (PullRequest, error) { return f.pr, nil }

func (f *fakePlatform) Diff(_ context.Context, base, head string) (string, error) {
	d, ok := f.diffs[base+".."+head]
	if !ok {
		return "", ErrNoIncrementalDiff
	}
	return d, nil
}

func (f *fakePlatform) ConfigFile(_ context.Context, ref string) ([]byte, error) {
	f.configRef = ref
	if c, ok := f.configs[ref]; ok {
		return []byte(c), nil
	}
	return nil, nil
}

func (f *fakePlatform) Existing(context.Context) (Existing, error) {
	ex := Existing{Fingerprints: map[string]bool{}, SummaryID: f.summaryID, SummaryBody: f.summary}
	for _, c := range f.comments {
		if fp, ok := ParseFingerprint(c.Body); ok {
			ex.Fingerprints[fp] = true
		}
	}
	return ex, nil
}

func (f *fakePlatform) CreateReview(_ context.Context, _, _ string, comments []Comment) error {
	f.reviews++
	f.comments = append(f.comments, comments...)
	return nil
}

func (f *fakePlatform) UpsertSummary(_ context.Context, id int64, body string) error {
	if id == 0 {
		f.summaryID = 99
	} else if id != f.summaryID {
		return fmt.Errorf("unknown summary %d", id)
	}
	f.summary = body
	return nil
}

func newFileDiff(path string, lines ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n@@ -0,0 +1,%d @@\n", path, path, path, len(lines))
	for _, l := range lines {
		b.WriteString("+" + l + "\n")
	}
	return b.String()
}

// sqlMock flags any line containing "query(" as a security issue, wording the
// message differently on every call like a real model would.
func sqlMock() *llm.Mock {
	calls := 0
	m := &llm.Mock{}
	m.Func = func(_ context.Context, req llm.Request) (llm.Response, error) {
		calls++
		var fs []finding.Finding
		var path string
		for _, line := range strings.Split(req.Prompt, "\n") {
			if strings.HasPrefix(line, "### ") {
				path = strings.Fields(line)[1]
			}
			if strings.Contains(line, "query(") {
				var n int
				_, _ = fmt.Sscanf(strings.TrimSpace(line), "%d", &n)
				fs = append(fs, finding.Finding{Path: path, Line: n, Severity: finding.High, Category: finding.Security,
					Message: fmt.Sprintf("SQL injection (wording %d)", calls)})
			}
		}
		return llm.Response{Text: answer(fs...), Model: req.Model, Usage: llm.Usage{InputTokens: 10, Calls: 1}}, nil
	}
	return m
}

func TestRunnerFullThenIncremental(t *testing.T) {
	v1 := newFileDiff("db.go", "package db", `rows := query("SELECT * FROM t WHERE id=" + id)`)
	// v2 adds a line at the top (shifting the vulnerable line) and a new file.
	v2 := newFileDiff("db.go", "package db", "// added", `rows := query("SELECT * FROM t WHERE id=" + id)`) +
		newFileDiff("api.go", "package api", `query("DELETE FROM u WHERE n='" + n + "'")`)
	inc := "diff --git a/db.go b/db.go\n--- a/db.go\n+++ b/db.go\n@@ -1,2 +1,3 @@\n package db\n+// added\n " +
		`rows := query("SELECT * FROM t WHERE id=" + id)` + "\n" + newFileDiff("api.go", "package api", `query("DELETE FROM u WHERE n='" + n + "'")`)

	p := &fakePlatform{
		pr:      PullRequest{Number: 7, Title: "DB access", BaseSHA: "base000", HeadSHA: "head111"},
		diffs:   map[string]string{"base000..head111": v1},
		configs: map[string]string{"base000": "min_severity: medium\n", "head111": "max_comments: 1\n"},
	}
	mock := sqlMock()
	runner := &Runner{Engine: quietEngine(mock)}

	// First push: full review.
	out, err := runner.Run(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if out.Incremental || len(p.comments) != 1 || p.comments[0].Line != 2 {
		t.Fatalf("first run: incremental=%v comments=%+v", out.Incremental, p.comments)
	}
	if p.configRef != "base000" {
		t.Errorf("config read from %q, want the base commit", p.configRef)
	}
	st, err := DecodeState(p.summary)
	if err != nil || st.SHA != "head111" || st.Posted[finding.High] != 1 {
		t.Fatalf("state after first run = %+v, %v", st, err)
	}

	// Same head again: nothing to do.
	out, err = runner.Run(context.Background(), p)
	if err != nil || !out.Skipped {
		t.Fatalf("rerun on same head: %+v, %v", out, err)
	}

	// Second push: incremental, the shifted db.go issue is not repeated.
	p.pr.HeadSHA = "head222"
	p.diffs["base000..head222"] = v2
	p.diffs["head111..head222"] = inc
	out, err = runner.Run(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Incremental || out.Result.Duplicates != 1 {
		t.Errorf("second run: incremental=%v duplicates=%d", out.Incremental, out.Result.Duplicates)
	}
	if len(p.comments) != 2 || p.comments[1].Path != "api.go" || p.reviews != 2 {
		t.Fatalf("comments = %+v reviews = %d", p.comments, p.reviews)
	}
	st, _ = DecodeState(p.summary)
	if st.SHA != "head222" || st.Posted[finding.High] != 2 {
		t.Errorf("state = %+v", st)
	}
	if !strings.Contains(p.summary, "Incremental review of `head111..head222`") || !strings.Contains(p.summary, "already reported") {
		t.Errorf("summary =\n%s", p.summary)
	}
	if p.summaryID != 99 {
		t.Error("summary should be updated in place")
	}
}

func TestRunnerFallsBackAfterForcePush(t *testing.T) {
	p := &fakePlatform{
		pr:      PullRequest{Number: 1, BaseSHA: "b", HeadSHA: "new"},
		diffs:   map[string]string{"b..new": newFileDiff("a.go", "x")},
		summary: SummaryBody(SummaryInput{Result: &Result{}, HeadSHA: "gone", State: State{SHA: "gone"}}),
	}
	out, err := (&Runner{Engine: quietEngine(&llm.Mock{})}).Run(context.Background(), p)
	if err != nil || out.Incremental {
		t.Fatalf("out = %+v err = %v, want a full review", out, err)
	}
}

func TestRunnerReportsFailureWithoutAdvancingState(t *testing.T) {
	boom := &llm.Error{Provider: "mock", Kind: llm.Permanent, Err: errors.New("invalid api key")}
	p := &fakePlatform{
		pr:    PullRequest{Number: 1, BaseSHA: "b", HeadSHA: "h"},
		diffs: map[string]string{"b..h": newFileDiff("a.go", "x")},
	}
	mock := &llm.Mock{Func: func(context.Context, llm.Request) (llm.Response, error) { return llm.Response{}, boom }}
	_, err := (&Runner{Engine: quietEngine(mock)}).Run(context.Background(), p)
	if !errors.Is(err, ErrAllChunksFailed) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(p.summary, "failed") || !strings.Contains(p.summary, "invalid api key") {
		t.Errorf("summary = %s", p.summary)
	}
	if st, _ := DecodeState(p.summary); st.SHA != "" {
		t.Errorf("state advanced to %q after a failure", st.SHA)
	}
}

func TestRunnerRejectsInvalidConfig(t *testing.T) {
	p := &fakePlatform{pr: PullRequest{BaseSHA: "b", HeadSHA: "h"}, configs: map[string]string{"b": "concurrency: 0\n"}}
	if _, err := (&Runner{Engine: quietEngine(&llm.Mock{})}).Run(context.Background(), p); err == nil || !strings.Contains(err.Error(), "concurrency") {
		t.Fatalf("err = %v", err)
	}
}

func TestFingerprint(t *testing.T) {
	base := finding.Finding{Path: "a.go", Line: 10, Category: finding.Bug, Message: "x is nil"}
	fp := Fingerprint(base, "\tif x.y {")

	moved := base
	moved.Line, moved.Message = 25, "x may be nil here"
	if Fingerprint(moved, "if   x.y {  ") != fp {
		t.Error("fingerprint should ignore line number, wording and whitespace")
	}
	for name, f := range map[string]finding.Finding{
		"other file":     {Path: "b.go", Category: finding.Bug},
		"other category": {Path: "a.go", Category: finding.Security},
		"rule":           {Path: "a.go", Category: finding.Bug, RuleID: "r1"},
	} {
		if Fingerprint(f, "if x.y {") == fp {
			t.Errorf("%s: fingerprint should change", name)
		}
	}
	if Fingerprint(base, "if x.z {") == fp {
		t.Error("different code should change the fingerprint")
	}
	got, ok := ParseFingerprint("text\n" + FingerprintMarker(fp))
	if !ok || got != fp {
		t.Errorf("ParseFingerprint = %q %v", got, ok)
	}
}

func TestStateRoundTrip(t *testing.T) {
	in := State{SHA: "abc", Posted: map[finding.Severity]int{finding.High: 2}}
	body := SummaryBody(SummaryInput{Result: &Result{}, HeadSHA: "abc", State: in})
	if !IsSummary(body) {
		t.Fatal("summary marker missing")
	}
	out, err := DecodeState(body)
	if err != nil || out.SHA != "abc" || out.Posted[finding.High] != 2 {
		t.Errorf("DecodeState = %+v %v", out, err)
	}
	if _, err := DecodeState("no marker"); err == nil {
		t.Error("want error without marker")
	}
}

func TestCommentBody(t *testing.T) {
	body := CommentBody(finding.Finding{
		Severity: finding.High, Category: finding.Security, RuleID: "sql",
		Message: "Query built by concatenation.", Suggestion: `db.Query("... WHERE id = ?", id)`, Fingerprint: "0123456789abcdef",
	})
	for _, want := range []string{"🔴 **High** · security · rule `sql`", "```\ndb.Query", "<!-- reviewbot:fp=0123456789abcdef -->"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
}
