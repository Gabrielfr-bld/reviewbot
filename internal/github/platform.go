package github

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/Gabrielfr-bld/reviewbot/internal/config"
	"github.com/Gabrielfr-bld/reviewbot/internal/review"
)

// PullRequest implements review.Platform for one GitHub pull request.
type PullRequest struct {
	Client *Client
	Owner  string
	Repo   string
	Number int
	// BotLogin is the account the reviewer posts as ("my-app[bot]" or
	// "github-actions[bot]"). Only its comments are trusted as state, so
	// nobody can hide findings or forge the last reviewed commit by writing
	// a comment that contains the hidden markers. Empty trusts everyone.
	BotLogin string
	Logger   *slog.Logger

	once  sync.Once
	pr    review.PullRequest
	prErr error
}

var _ review.Platform = (*PullRequest)(nil)

func (p *PullRequest) repoPath() string {
	return "/repos/" + url.PathEscape(p.Owner) + "/" + url.PathEscape(p.Repo)
}

// PullRequest implements review.Platform. The result is cached, since the
// runner and Diff both need it.
func (p *PullRequest) PullRequest(ctx context.Context) (review.PullRequest, error) {
	p.once.Do(func() {
		var raw struct {
			Number int    `json:"number"`
			Title  string `json:"title"`
			Body   string `json:"body"`
			Head   struct {
				SHA string `json:"sha"`
			} `json:"head"`
			Base struct {
				SHA string `json:"sha"`
			} `json:"base"`
		}
		p.prErr = p.Client.do(ctx, http.MethodGet, fmt.Sprintf("%s/pulls/%d", p.repoPath(), p.Number), "", nil, &raw)
		p.pr = review.PullRequest{Number: raw.Number, Title: raw.Title, Body: raw.Body, BaseSHA: raw.Base.SHA, HeadSHA: raw.Head.SHA}
	})
	return p.pr, p.prErr
}

// Diff implements review.Platform.
//
// The full PR diff comes from the pull request itself, which GitHub computes
// against the merge base. Any other range uses the compare API, which is
// checked first: when the old head is no longer an ancestor of the new one
// (force-push, rebase) the incremental diff would be misleading, so
// ErrNoIncrementalDiff tells the runner to review everything again.
func (p *PullRequest) Diff(ctx context.Context, base, head string) (string, error) {
	pr, err := p.PullRequest(ctx)
	if err != nil {
		return "", err
	}
	var body []byte
	if base == pr.BaseSHA && head == pr.HeadSHA {
		err = p.Client.do(ctx, http.MethodGet, fmt.Sprintf("%s/pulls/%d", p.repoPath(), p.Number), acceptDiff, nil, &body)
		return string(body), err
	}

	cmpPath := fmt.Sprintf("%s/compare/%s...%s", p.repoPath(), url.PathEscape(base), url.PathEscape(head))
	var meta struct {
		Status string `json:"status"`
	}
	if err := p.Client.do(ctx, http.MethodGet, cmpPath+"?per_page=1", "", nil, &meta); err != nil {
		if IsNotFound(err) {
			return "", fmt.Errorf("%w: %s not found", review.ErrNoIncrementalDiff, base)
		}
		return "", err
	}
	if meta.Status != "ahead" {
		return "", fmt.Errorf("%w: %s is %s of %s", review.ErrNoIncrementalDiff, head, meta.Status, base)
	}
	err = p.Client.do(ctx, http.MethodGet, cmpPath, acceptDiff, nil, &body)
	return string(body), err
}

// ConfigFile implements review.Platform.
func (p *PullRequest) ConfigFile(ctx context.Context, ref string) ([]byte, error) {
	var body []byte
	path := fmt.Sprintf("%s/contents/%s?ref=%s", p.repoPath(), config.FileName, url.QueryEscape(ref))
	err := p.Client.do(ctx, http.MethodGet, path, acceptRaw, nil, &body)
	if IsNotFound(err) {
		return nil, nil
	}
	return body, err
}

type ghComment struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
}

func (p *PullRequest) trusted(c ghComment) bool {
	return p.BotLogin == "" || strings.EqualFold(c.User.Login, p.BotLogin)
}

// Existing implements review.Platform.
func (p *PullRequest) Existing(ctx context.Context) (review.Existing, error) {
	ex := review.Existing{Fingerprints: map[string]bool{}}
	err := paginate(ctx, p.Client, fmt.Sprintf("%s/pulls/%d/comments?per_page=100", p.repoPath(), p.Number), func(page []ghComment) {
		for _, c := range page {
			if !p.trusted(c) {
				continue
			}
			if fp, ok := review.ParseFingerprint(c.Body); ok {
				ex.Fingerprints[fp] = true
			}
		}
	})
	if err != nil {
		return ex, fmt.Errorf("list review comments: %w", err)
	}
	err = paginate(ctx, p.Client, fmt.Sprintf("%s/issues/%d/comments?per_page=100", p.repoPath(), p.Number), func(page []ghComment) {
		for _, c := range page {
			if p.trusted(c) && review.IsSummary(c.Body) {
				ex.SummaryID, ex.SummaryBody = c.ID, c.Body
			}
		}
	})
	if err != nil {
		return ex, fmt.Errorf("list issue comments: %w", err)
	}
	return ex, nil
}

type reviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

// CreateReview implements review.Platform. All comments go in one review so
// the author gets a single notification. GitHub rejects the whole review
// (422) if any comment does not map to the diff; in that case each comment is
// posted on its own and the ones that still fail are skipped.
func (p *PullRequest) CreateReview(ctx context.Context, commitSHA, body string, comments []review.Comment) error {
	rc := make([]reviewComment, len(comments))
	for i, c := range comments {
		rc[i] = reviewComment{Path: c.Path, Line: c.Line, Side: "RIGHT", Body: c.Body}
	}
	payload := map[string]any{"commit_id": commitSHA, "body": body, "event": "COMMENT", "comments": rc}
	err := p.Client.do(ctx, http.MethodPost, fmt.Sprintf("%s/pulls/%d/reviews", p.repoPath(), p.Number), "", payload, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnprocessableEntity {
		return err
	}

	p.logger().WarnContext(ctx, "review rejected, posting comments one by one", "err", err)
	posted := 0
	for _, c := range rc {
		one := map[string]any{"commit_id": commitSHA, "path": c.Path, "line": c.Line, "side": c.Side, "body": c.Body}
		if err := p.Client.do(ctx, http.MethodPost, fmt.Sprintf("%s/pulls/%d/comments", p.repoPath(), p.Number), "", one, nil); err != nil {
			p.logger().WarnContext(ctx, "skipping comment", "path", c.Path, "line", c.Line, "err", err)
			continue
		}
		posted++
	}
	if posted == 0 && len(rc) > 0 {
		return fmt.Errorf("no comment could be posted: %w", err)
	}
	return nil
}

// UpsertSummary implements review.Platform.
func (p *PullRequest) UpsertSummary(ctx context.Context, id int64, body string) error {
	payload := map[string]string{"body": body}
	if id == 0 {
		return p.Client.do(ctx, http.MethodPost, fmt.Sprintf("%s/issues/%d/comments", p.repoPath(), p.Number), "", payload, nil)
	}
	return p.Client.do(ctx, http.MethodPatch, fmt.Sprintf("%s/issues/comments/%d", p.repoPath(), id), "", payload, nil)
}

func (p *PullRequest) logger() *slog.Logger {
	if p.Logger != nil {
		return p.Logger
	}
	return slog.Default()
}

var nextLink = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// paginate GETs every page of a list endpoint, following the Link header.
func paginate[T any](ctx context.Context, c *Client, path string, each func([]T)) error {
	base := strings.TrimRight(cmpOr(c.BaseURL, DefaultBaseURL), "/")
	for pages := 0; path != "" && pages < 50; pages++ {
		var page []T
		hdr, err := c.doRaw(ctx, http.MethodGet, path, "", nil, &page)
		if err != nil {
			return err
		}
		each(page)
		path = ""
		if m := nextLink.FindStringSubmatch(hdr.Get("Link")); m != nil {
			path = strings.TrimPrefix(m[1], base)
		}
	}
	return nil
}
