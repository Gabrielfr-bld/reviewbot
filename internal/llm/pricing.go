package llm

// Price is the cost of a model in USD per million tokens.
type Price struct {
	Input, Output, CacheRead, CacheWrite float64
}

// Prices for the models the reviewer is expected to run on (Anthropic list
// prices, first-party API). Cache writes cost 1.25x input for the 5-minute TTL.
// Unknown models cost 0, which the metrics make visible as "unpriced".
var Prices = map[string]Price{
	"claude-fable-5-2":  {Input: 8, Output: 40, CacheRead: 0.20, CacheWrite: 10},
	"claude-opus-5-5":   {Input: 4, Output: 20, CacheRead: 0.20, CacheWrite: 5},
	"claude-opus-5":     {Input: 5, Output: 25, CacheRead: 0.50, CacheWrite: 6.25},
	"claude-sonnet-5-5": {Input: 2, Output: 10, CacheRead: 0.10, CacheWrite: 2.50},
	"claude-haiku-5-5":  {Input: 0.10, Output: 0.50, CacheRead: 0.01, CacheWrite: 0.125},
}

// Cost estimates the USD cost of usage on model. The second result is false
// when the model has no known price.
func Cost(model string, u Usage) (float64, bool) {
	p, ok := Prices[model]
	if !ok {
		return 0, false
	}
	const perM = 1_000_000.0
	return float64(u.InputTokens)*p.Input/perM +
		float64(u.OutputTokens)*p.Output/perM +
		float64(u.CacheReadTokens)*p.CacheRead/perM +
		float64(u.CacheWriteTokens)*p.CacheWrite/perM, true
}
