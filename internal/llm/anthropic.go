package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// AnthropicOptions configures NewAnthropic.
type AnthropicOptions struct {
	// APIKey overrides ANTHROPIC_API_KEY.
	APIKey string
	// BaseURL overrides the API endpoint (tests, proxies).
	BaseURL string
	// Timeout per HTTP request.
	Timeout time.Duration
	// DisableFallbacks turns off server-side refusal fallbacks.
	DisableFallbacks bool
}

// Anthropic is the Claude provider.
//
// It uses the beta Messages endpoint for two features:
//   - structured outputs (output_config.format): the answer is constrained to
//     ResultSchema, so malformed JSON is practically eliminated;
//   - server-side fallbacks: if a safety classifier declines a chunk (security
//     code sometimes trips them), another model answers within the same call
//     instead of the chunk being lost.
//
// The system prompt is marked for prompt caching: it is identical for every
// chunk of a review, so after the first call it is billed at the cache-read
// rate (a tenth of the input price).
type Anthropic struct {
	client    anthropic.Client
	fallbacks bool
}

// NewAnthropic builds the provider. SDK retries are disabled because WithRetry
// owns retrying for every provider.
func NewAnthropic(opts AnthropicOptions) *Anthropic {
	reqOpts := []option.RequestOption{option.WithMaxRetries(0)}
	if opts.APIKey != "" {
		reqOpts = append(reqOpts, option.WithAPIKey(opts.APIKey))
	}
	if opts.BaseURL != "" {
		reqOpts = append(reqOpts, option.WithBaseURL(opts.BaseURL))
	}
	if opts.Timeout > 0 {
		reqOpts = append(reqOpts, option.WithRequestTimeout(opts.Timeout))
	}
	return &Anthropic{client: anthropic.NewClient(reqOpts...), fallbacks: !opts.DisableFallbacks}
}

// Name implements Provider.
func (a *Anthropic) Name() string { return "anthropic" }

// Complete implements Provider.
func (a *Anthropic) Complete(ctx context.Context, req Request) (Response, error) {
	params := a.params(req)
	msg, err := a.client.Beta.Messages.New(ctx, params)
	if err != nil {
		return Response{}, classifyAnthropicError(ctx, err)
	}

	var text strings.Builder
	for _, block := range msg.Content {
		if tb, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			text.WriteString(tb.Text)
		}
	}
	usage := Usage{
		InputTokens:      int(msg.Usage.InputTokens),
		OutputTokens:     int(msg.Usage.OutputTokens),
		CacheReadTokens:  int(msg.Usage.CacheReadInputTokens),
		CacheWriteTokens: int(msg.Usage.CacheCreationInputTokens),
		Calls:            1,
	}
	if msg.StopReason == anthropic.BetaStopReasonRefusal {
		return Response{}, &Error{
			Provider: a.Name(), Kind: Refused,
			Err: fmt.Errorf("model declined (category %q): %s", msg.StopDetails.Category, msg.StopDetails.Explanation),
		}
	}
	return Response{
		Text:      text.String(),
		Model:     msg.Model,
		Usage:     usage,
		Truncated: msg.StopReason == anthropic.BetaStopReasonMaxTokens,
	}, nil
}

func (a *Anthropic) params(req Request) anthropic.BetaMessageNewParams {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 16000
	}
	messages := []anthropic.BetaMessageParam{
		anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(req.Prompt)),
	}
	for _, t := range req.Repairs {
		messages = append(messages,
			anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{
				Content: []anthropic.BetaContentBlockParamUnion{anthropic.NewBetaTextBlock(t.Assistant)},
			}},
			anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(t.User)),
		)
	}

	params := anthropic.BetaMessageNewParams{
		Model:     req.Model,
		MaxTokens: int64(maxTokens),
		System: []anthropic.BetaTextBlockParam{{
			Text:         req.System,
			CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		}},
		Messages: messages,
	}
	if req.Schema != nil {
		params.OutputConfig.Format = anthropic.BetaJSONOutputFormatParam{Schema: req.Schema}
	}
	if req.Effort != "" {
		params.OutputConfig.Effort = anthropic.BetaOutputConfigEffort(req.Effort)
	}
	if a.fallbacks {
		params.Betas = append(params.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01)
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
	}
	return params
}

// classifyAnthropicError maps SDK errors onto ErrorKind.
func classifyAnthropicError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return err
	}
	e := &Error{Provider: "anthropic", Kind: Transient, Err: err}
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		e.StatusCode = apiErr.StatusCode
		switch {
		case apiErr.StatusCode == http.StatusTooManyRequests:
			e.Kind = RateLimited
			if apiErr.Response != nil {
				e.RetryAfter = parseRetryAfter(apiErr.Response.Header.Get("Retry-After"))
			}
		case apiErr.StatusCode == http.StatusRequestTimeout,
			apiErr.StatusCode == http.StatusConflict,
			apiErr.StatusCode >= 500: // includes 529 overloaded
			e.Kind = Transient
		default:
			e.Kind = Permanent
		}
	}
	// Anything that is not an API error (DNS, connection reset, timeout) is
	// treated as transient.
	return e
}

func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseFloat(v, 64); err == nil && secs > 0 {
		return time.Duration(secs * float64(time.Second))
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}
