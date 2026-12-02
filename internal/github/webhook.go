// Package github adapts GitHub to the review core: webhook verification,
// GitHub App authentication and a small REST client that implements
// review.Platform. It uses net/http directly; the reviewer needs about ten
// endpoints, which does not justify a large client library.
package github

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ErrBadSignature is returned when a webhook payload fails verification.
var ErrBadSignature = errors.New("invalid webhook signature")

// VerifySignature checks the X-Hub-Signature-256 header against the payload.
// The comparison is constant-time so the signature cannot be guessed byte by
// byte from response timings.
func VerifySignature(secret, payload []byte, header string) error {
	if len(secret) == 0 {
		return errors.New("webhook secret is not configured")
	}
	sig, ok := strings.CutPrefix(header, "sha256=")
	if !ok {
		return ErrBadSignature
	}
	got, err := hex.DecodeString(sig)
	if err != nil {
		return ErrBadSignature
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(payload)
	if !hmac.Equal(got, mac.Sum(nil)) {
		return ErrBadSignature
	}
	return nil
}

// Sign computes the X-Hub-Signature-256 value for a payload (used in tests
// and by tools that replay deliveries).
func Sign(secret, payload []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(payload)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// PullRequestEvent is the part of a pull_request webhook payload the reviewer
// uses.
type PullRequestEvent struct {
	Action      string `json:"action"`
	Number      int    `json:"number"`
	PullRequest struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		Draft bool   `json:"draft"`
		State string `json:"state"`
		Head  struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			SHA string `json:"sha"`
		} `json:"base"`
	} `json:"pull_request"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
}

// ParsePullRequestEvent decodes and sanity-checks a pull_request payload.
func ParsePullRequestEvent(payload []byte) (*PullRequestEvent, error) {
	var ev PullRequestEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		return nil, fmt.Errorf("decode pull_request event: %w", err)
	}
	if ev.Number <= 0 || ev.Repository.FullName == "" || ev.PullRequest.Head.SHA == "" {
		return nil, errors.New("pull_request event is missing number, repository or head sha")
	}
	return &ev, nil
}

// ShouldReview reports whether the event should trigger a review: a PR that
// was opened, received commits, was reopened or left draft state.
func (e *PullRequestEvent) ShouldReview() bool {
	if e.PullRequest.Draft || e.PullRequest.State == "closed" {
		return false
	}
	switch e.Action {
	case "opened", "synchronize", "reopened", "ready_for_review":
		return true
	}
	return false
}

// Repo splits "owner/name".
func (e *PullRequestEvent) Repo() (owner, name string) {
	owner, name, _ = strings.Cut(e.Repository.FullName, "/")
	return owner, name
}
