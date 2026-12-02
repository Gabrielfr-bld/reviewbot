package llm

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"
)

// RetryPolicy configures WithRetry.
type RetryPolicy struct {
	// MaxAttempts includes the first call.
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
	// OnRetry, if set, is called before each wait (for logs and metrics).
	OnRetry func(provider string, attempt int, err error, wait time.Duration)
}

// DefaultRetryPolicy suits API rate limits: up to 5 calls over roughly a
// minute in the worst case.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{MaxAttempts: 5, BaseDelay: time.Second, MaxDelay: 30 * time.Second}
}

// WithRetry wraps p so rate-limit and transient errors are retried with
// exponential backoff and full jitter, honouring Retry-After when the server
// sends it. Permanent errors, refusals and context cancellation return at once.
//
// Retrying here instead of in each SDK keeps the behaviour identical across
// providers and lets every retry show up in the metrics.
func WithRetry(p Provider, pol RetryPolicy) Provider {
	if pol.MaxAttempts < 1 {
		pol.MaxAttempts = 1
	}
	return &retrying{Provider: p, pol: pol, sleep: sleepCtx}
}

type retrying struct {
	Provider
	pol   RetryPolicy
	sleep func(context.Context, time.Duration) error
}

func (r *retrying) Complete(ctx context.Context, req Request) (Response, error) {
	for attempt := 1; ; attempt++ {
		resp, err := r.Provider.Complete(ctx, req)
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil || attempt >= r.pol.MaxAttempts {
			return Response{}, err
		}
		kind := KindOf(err)
		if kind != RateLimited && kind != Transient {
			return Response{}, err
		}
		wait := r.backoff(attempt, err)
		if r.pol.OnRetry != nil {
			r.pol.OnRetry(r.Name(), attempt, err, wait)
		}
		if serr := r.sleep(ctx, wait); serr != nil {
			return Response{}, err
		}
	}
}

func (r *retrying) backoff(attempt int, err error) time.Duration {
	var e *Error
	if errors.As(err, &e) && e.RetryAfter > 0 {
		return min(e.RetryAfter, 2*r.pol.MaxDelay)
	}
	ceiling := r.pol.BaseDelay << (attempt - 1)
	if ceiling <= 0 || ceiling > r.pol.MaxDelay {
		ceiling = r.pol.MaxDelay
	}
	// Full jitter spreads retries from concurrent workers so they do not hit
	// the rate limit again in lockstep.
	return time.Duration(rand.Int64N(int64(ceiling) + 1)) //nolint:gosec // jitter, not security
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
