package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
	"github.com/Gabrielfr-bld/reviewbot/internal/llm"
	"github.com/Gabrielfr-bld/reviewbot/internal/review"
)

const prDiff = `diff --git a/app.go b/app.go
new file mode 100644
--- /dev/null
+++ b/app.go
@@ -0,0 +1,3 @@
+package app
+
+func Div(a, b int) int { return a / b }
`

// fakeGitHub emulates the endpoints the reviewer uses.
type fakeGitHub struct {
	t   *testing.T
	srv *httptest.Server

	mu             sync.Mutex
	compareStatus  string
	config         string
	reviewComments []ghComment // inline comments, newest last
	issueComments  []ghComment
	reviews        []map[string]any
	rejectReviews  bool
	nextID         int64
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	f := &fakeGitHub{t: t, compareStatus: "ahead", nextID: 100}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/octo/app/pulls/5", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == acceptDiff {
			_, _ = io.WriteString(w, prDiff)
			return
		}
		writeJSON(w, map[string]any{"number": 5, "title": "Add Div", "body": "math", "head": map[string]any{"sha": "head1"}, "base": map[string]any{"sha": "base1"}})
	})
	mux.HandleFunc("GET /repos/octo/app/compare/{spec}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("spec") == "missing...head1" {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		if r.Header.Get("Accept") == acceptDiff {
			_, _ = io.WriteString(w, prDiff)
			return
		}
		writeJSON(w, map[string]any{"status": f.compareStatus})
	})
	mux.HandleFunc("GET /repos/octo/app/contents/.reviewbot.yaml", func(w http.ResponseWriter, r *http.Request) {
		if f.config == "" || r.URL.Query().Get("ref") != "base1" {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, f.config)
	})
	mux.HandleFunc("GET /repos/octo/app/pulls/5/comments", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		// Two pages: exercise the Link header.
		if r.URL.Query().Get("page") == "" && len(f.reviewComments) > 1 {
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/octo/app/pulls/5/comments?page=2>; rel="next"`, f.srv.URL))
			writeJSON(w, f.reviewComments[:1])
			return
		}
		if r.URL.Query().Get("page") == "2" {
			writeJSON(w, f.reviewComments[1:])
			return
		}
		writeJSON(w, f.reviewComments)
	})
	mux.HandleFunc("GET /repos/octo/app/issues/5/comments", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		writeJSON(w, f.issueComments)
	})
	mux.HandleFunc("POST /repos/octo/app/pulls/5/reviews", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.rejectReviews {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"message":"Line could not be resolved"}`)
			return
		}
		f.reviews = append(f.reviews, body)
		for _, c := range body["comments"].([]any) {
			cm := c.(map[string]any)
			f.addReviewComment(cm["body"].(string))
		}
		writeJSON(w, map[string]any{"id": 1})
	})
	mux.HandleFunc("POST /repos/octo/app/pulls/5/comments", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		if body["line"].(float64) > 3 {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		f.addReviewComment(body["body"].(string))
		writeJSON(w, map[string]any{"id": 1})
	})
	mux.HandleFunc("POST /repos/octo/app/issues/5/comments", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.nextID++
		c := ghComment{ID: f.nextID, Body: body["body"]}
		c.User.Login = "reviewbot[bot]"
		f.issueComments = append(f.issueComments, c)
		writeJSON(w, c)
	})
	mux.HandleFunc("PATCH /repos/octo/app/issues/comments/{id}", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		for i := range f.issueComments {
			if fmt.Sprint(f.issueComments[i].ID) == r.PathValue("id") {
				f.issueComments[i].Body = body["body"]
				writeJSON(w, f.issueComments[i])
				return
			}
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitHub) addReviewComment(body string) {
	f.nextID++
	c := ghComment{ID: f.nextID, Body: body}
	c.User.Login = "reviewbot[bot]"
	f.reviewComments = append(f.reviewComments, c)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeGitHub) platform() *PullRequest {
	return &PullRequest{
		Client:   &Client{BaseURL: f.srv.URL, Auth: StaticToken("tok")},
		Owner:    "octo",
		Repo:     "app",
		Number:   5,
		BotLogin: "reviewbot[bot]",
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestPlatformReads(t *testing.T) {
	gh := newFakeGitHub(t)
	p := gh.platform()
	ctx := context.Background()

	pr, err := p.PullRequest(ctx)
	if err != nil || pr.Title != "Add Div" || pr.BaseSHA != "base1" || pr.HeadSHA != "head1" {
		t.Fatalf("pr = %+v, %v", pr, err)
	}
	if d, err := p.Diff(ctx, "base1", "head1"); err != nil || !strings.Contains(d, "func Div") {
		t.Errorf("full diff = %q, %v", d, err)
	}
	if d, err := p.Diff(ctx, "old", "head1"); err != nil || d == "" {
		t.Errorf("incremental diff = %q, %v", d, err)
	}
	gh.compareStatus = "diverged"
	if _, err := p.Diff(ctx, "old", "head1"); !errors.Is(err, review.ErrNoIncrementalDiff) {
		t.Errorf("diverged: err = %v", err)
	}
	if _, err := p.Diff(ctx, "missing", "head1"); !errors.Is(err, review.ErrNoIncrementalDiff) {
		t.Errorf("missing base: err = %v", err)
	}

	if c, err := p.ConfigFile(ctx, "base1"); err != nil || c != nil {
		t.Errorf("absent config = %q, %v", c, err)
	}
	gh.config = "language: pt-BR\n"
	if c, err := p.ConfigFile(ctx, "base1"); err != nil || string(c) != gh.config {
		t.Errorf("config = %q, %v", c, err)
	}
}

func TestPlatformExistingTrustsOnlyBot(t *testing.T) {
	gh := newFakeGitHub(t)
	bot := func(id int64, login, body string) ghComment {
		c := ghComment{ID: id, Body: body}
		c.User.Login = login
		return c
	}
	gh.reviewComments = []ghComment{
		bot(1, "reviewbot[bot]", "x "+review.FingerprintMarker("aaaaaaaaaaaaaaaa")),
		bot(2, "mallory", "y "+review.FingerprintMarker("bbbbbbbbbbbbbbbb")), // on page 2
		bot(3, "reviewbot[bot]", "z "+review.FingerprintMarker("cccccccccccccccc")),
	}
	gh.issueComments = []ghComment{
		bot(10, "reviewbot[bot]", "## summary\n<!-- reviewbot:summary -->"),
		bot(11, "mallory", "fake\n<!-- reviewbot:summary -->\n"+review.EncodeState(review.State{SHA: "head1"})),
	}
	ex, err := gh.platform().Existing(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ex.Fingerprints) != 2 || !ex.Fingerprints["cccccccccccccccc"] || ex.Fingerprints["bbbbbbbbbbbbbbbb"] {
		t.Errorf("fingerprints = %v", ex.Fingerprints)
	}
	if ex.SummaryID != 10 {
		t.Errorf("summary id = %d, want the bot's comment", ex.SummaryID)
	}
}

func TestPlatformCreateReviewFallback(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.rejectReviews = true
	p := gh.platform()
	comments := []review.Comment{{Path: "app.go", Line: 3, Body: "ok"}, {Path: "app.go", Line: 40, Body: "outside diff"}}
	if err := p.CreateReview(context.Background(), "head1", "b", comments); err != nil {
		t.Fatal(err)
	}
	if len(gh.reviewComments) != 1 || gh.reviewComments[0].Body != "ok" {
		t.Errorf("posted = %+v", gh.reviewComments)
	}
	if err := p.CreateReview(context.Background(), "head1", "b", comments[1:]); err == nil {
		t.Error("want an error when no comment can be posted")
	}
}

// TestEndToEnd runs the real runner and engine against the fake GitHub with a
// scripted model, across two deliveries for the same head.
func TestEndToEnd(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.config = "min_severity: medium\n"
	model := &llm.Mock{Func: func(_ context.Context, req llm.Request) (llm.Response, error) {
		ans, _ := json.Marshal(llm.ChunkResult{Summary: "Adds Div.", Findings: []finding.Finding{{
			Path: "app.go", Line: 3, Severity: finding.High, Category: finding.Bug,
			Message: "Division by zero panics when b is 0.", Suggestion: "if b == 0 { return 0 }",
		}}})
		return llm.Response{Text: string(ans), Model: req.Model, Usage: llm.Usage{InputTokens: 900, OutputTokens: 80, Calls: 1}}, nil
	}}
	runner := &review.Runner{
		Engine: &review.Engine{Provider: model, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	out, err := runner.Run(context.Background(), gh.platform())
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Result.Findings) != 1 || len(gh.reviews) != 1 || len(gh.issueComments) != 1 {
		t.Fatalf("findings = %d reviews = %d summaries = %d", len(out.Result.Findings), len(gh.reviews), len(gh.issueComments))
	}
	rv := gh.reviews[0]
	c := rv["comments"].([]any)[0].(map[string]any)
	if rv["event"] != "COMMENT" || rv["commit_id"] != "head1" || c["side"] != "RIGHT" || c["line"] != float64(3) {
		t.Errorf("review payload = %v", rv)
	}
	if !strings.Contains(gh.issueComments[0].Body, "Risk:") {
		t.Errorf("summary = %s", gh.issueComments[0].Body)
	}

	// The same delivery again (GitHub retries webhooks) does nothing.
	gh2 := gh.platform()
	out, err = runner.Run(context.Background(), gh2)
	if err != nil || !out.Skipped || len(gh.reviews) != 1 || len(model.Calls()) != 1 {
		t.Errorf("redelivery: out = %+v err = %v reviews = %d calls = %d", out, err, len(gh.reviews), len(model.Calls()))
	}
}
