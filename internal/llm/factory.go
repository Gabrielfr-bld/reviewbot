package llm

import (
	"fmt"
	"time"
)

// FactoryOptions holds what any provider might need.
type FactoryOptions struct {
	AnthropicAPIKey  string
	AnthropicBaseURL string
	Timeout          time.Duration
	Retry            RetryPolicy
}

// NewProvider builds a provider by name, wrapped with retries. Adding OpenAI
// or Ollama means one new case here and one Complete implementation.
func NewProvider(name string, opts FactoryOptions) (Provider, error) {
	var p Provider
	switch name {
	case "anthropic":
		p = NewAnthropic(AnthropicOptions{APIKey: opts.AnthropicAPIKey, BaseURL: opts.AnthropicBaseURL, Timeout: opts.Timeout})
	case "mock":
		p = &Mock{}
	default:
		return nil, fmt.Errorf("unknown provider %q (want anthropic or mock)", name)
	}
	if opts.Retry.MaxAttempts == 0 {
		hook := opts.Retry.OnRetry
		opts.Retry = DefaultRetryPolicy()
		opts.Retry.OnRetry = hook
	}
	return WithRetry(p, opts.Retry), nil
}
