package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultBaseURL is the public GitHub API.
const DefaultBaseURL = "https://api.github.com"

// Client is a minimal GitHub REST client.
type Client struct {
	BaseURL   string
	HTTP      *http.Client
	Auth      TokenSource
	UserAgent string
}

// APIError is a non-2xx response.
type APIError struct {
	StatusCode int
	Method     string
	Path       string
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("github %s %s: HTTP %d: %s", e.Method, e.Path, e.StatusCode, e.Message)
}

// IsNotFound reports whether err is a 404 from the API.
func IsNotFound(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.StatusCode == http.StatusNotFound
}

const (
	acceptJSON = "application/vnd.github+json"
	acceptDiff = "application/vnd.github.diff"
	acceptRaw  = "application/vnd.github.raw+json"
)

// maxBody bounds what is read from a response (diffs can be large).
const maxBody = 32 << 20

func (c *Client) do(ctx context.Context, method, path, accept string, in, out any) error {
	_, err := c.doRaw(ctx, method, path, accept, in, out)
	return err
}

// doRaw performs the request. When out is a *[]byte the raw body is stored;
// otherwise the body is decoded as JSON into out (if non-nil).
func (c *Client) doRaw(ctx context.Context, method, path, accept string, in, out any) (http.Header, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, body)
	if err != nil {
		return nil, err
	}
	if accept == "" {
		accept = acceptJSON
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", cmpOr(c.UserAgent, "reviewbot"))
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Auth != nil {
		tok, err := c.Auth.Token(ctx)
		if err != nil {
			return nil, fmt.Errorf("github auth: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("github %s %s: read body: %w", method, path, err)
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		return nil, &APIError{StatusCode: resp.StatusCode, Method: method, Path: path, Message: cmpOr(e.Message, strings.TrimSpace(string(data)))}
	}
	switch o := out.(type) {
	case nil:
	case *[]byte:
		*o = data
	default:
		if err := json.Unmarshal(data, out); err != nil {
			return nil, fmt.Errorf("github %s %s: decode: %w", method, path, err)
		}
	}
	return resp.Header, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
