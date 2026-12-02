package llm

import (
	"context"
	"sync"
)

// Mock is a scripted Provider for tests. Each call consumes the next entry of
// Responses; when they run out, Func (if set) answers. It is safe for
// concurrent use.
type Mock struct {
	Responses []MockResponse
	Func      func(ctx context.Context, req Request) (Response, error)

	mu    sync.Mutex
	calls []Request
}

// MockResponse is one scripted answer.
type MockResponse struct {
	Text  string
	Usage Usage
	Err   error
}

// Name implements Provider.
func (m *Mock) Name() string { return "mock" }

// Complete implements Provider.
func (m *Mock) Complete(ctx context.Context, req Request) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	m.mu.Lock()
	n := len(m.calls)
	m.calls = append(m.calls, req)
	var scripted *MockResponse
	if n < len(m.Responses) {
		scripted = &m.Responses[n]
	}
	m.mu.Unlock()

	if scripted != nil {
		if scripted.Err != nil {
			return Response{}, scripted.Err
		}
		u := scripted.Usage
		u.Calls = 1
		return Response{Text: scripted.Text, Model: req.Model, Usage: u}, nil
	}
	if m.Func != nil {
		return m.Func(ctx, req)
	}
	return Response{Text: `{"summary":"","findings":[]}`, Model: req.Model, Usage: Usage{Calls: 1}}, nil
}

// Calls returns a copy of every request received so far.
func (m *Mock) Calls() []Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Request(nil), m.calls...)
}
