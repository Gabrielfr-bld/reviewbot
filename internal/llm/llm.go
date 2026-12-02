// Package llm defines the provider-agnostic contract between the review engine
// and language models, plus the pieces every provider shares: the output
// schema, parsing and validation, retries, a mock and cost estimation.
//
// Providers are deliberately thin: they turn a Request into text and token
// usage. Everything that should behave the same regardless of the vendor
// (schema validation, repair prompts, backoff, metrics) lives here, so adding
// OpenAI or Ollama means writing one Complete method.
package llm

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Provider is a language model backend.
type Provider interface {
	// Name identifies the provider in logs and metrics ("anthropic", "mock").
	Name() string
	// Complete sends one request and returns the model's text answer.
	// Errors should be *Error so the retry layer can classify them.
	Complete(ctx context.Context, req Request) (Response, error)
}

// Request is one model call.
type Request struct {
	Model string
	// Effort is a hint for models that support it (low ... max).
	Effort string
	// System holds instructions that are identical for every chunk of a
	// review, so providers can cache them.
	System string
	// Prompt is the per-chunk user message.
	Prompt string
	// Repairs are earlier invalid answers and the feedback for each, replayed
	// as extra conversation turns.
	Repairs []Turn
	// Schema is the JSON Schema the answer must follow, for providers that
	// support constrained decoding.
	Schema map[string]any
	// MaxTokens caps the answer length.
	MaxTokens int
}

// Turn is a previous assistant answer followed by user feedback.
type Turn struct {
	Assistant string
	User      string
}

// Usage counts tokens for one or more calls.
type Usage struct {
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	Calls            int
}

// Add returns the sum of two usages.
func (u Usage) Add(o Usage) Usage {
	return Usage{
		InputTokens:      u.InputTokens + o.InputTokens,
		OutputTokens:     u.OutputTokens + o.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens + o.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens + o.CacheWriteTokens,
		Calls:            u.Calls + o.Calls,
	}
}

// Response is a model answer.
type Response struct {
	Text string
	// Model is the model that actually answered, which can differ from the
	// requested one when the provider falls back after a refusal.
	Model string
	Usage Usage
	// Truncated is true when the answer hit MaxTokens.
	Truncated bool
}

// ErrorKind classifies provider failures for the retry layer.
type ErrorKind int

const (
	// Permanent errors (bad request, auth) are not retried.
	Permanent ErrorKind = iota
	// RateLimited errors are retried after RetryAfter or a backoff.
	RateLimited
	// Transient errors (5xx, overload, network) are retried with backoff.
	Transient
	// Refused means the model declined to answer; retrying will not help.
	Refused
)

func (k ErrorKind) String() string {
	switch k {
	case RateLimited:
		return "rate_limited"
	case Transient:
		return "transient"
	case Refused:
		return "refused"
	default:
		return "permanent"
	}
}

// Error is a classified provider error.
type Error struct {
	Provider   string
	Kind       ErrorKind
	StatusCode int
	// RetryAfter is the server's requested wait, if any.
	RetryAfter time.Duration
	Err        error
}

func (e *Error) Error() string {
	if e.StatusCode != 0 {
		return fmt.Sprintf("%s: %s (HTTP %d): %v", e.Provider, e.Kind, e.StatusCode, e.Err)
	}
	return fmt.Sprintf("%s: %s: %v", e.Provider, e.Kind, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// KindOf returns the kind of err, treating unknown errors as permanent and
// context errors as permanent too (the caller gave up).
func KindOf(err error) ErrorKind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return Permanent
}
