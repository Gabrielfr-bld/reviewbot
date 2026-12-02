package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Generation is the outcome of Generate.
type Generation struct {
	Result ChunkResult
	Usage  Usage
	// Model is the model that produced the final answer.
	Model string
	// Repairs counts the extra calls made to fix invalid answers.
	Repairs int
	// Invalid describes problems left after the last repair. The findings in
	// Result are still valid; only the rejected ones were dropped.
	Invalid error
}

// Generate asks p for a ChunkResult and validates it. When the answer is not
// valid JSON or contains findings that fail validation, the model is shown its
// answer and the list of problems and asked again, up to maxRepairs times.
//
// Constrained decoding already guarantees the JSON shape on providers that
// support it, so repairs there are mostly about semantics: a line that is not
// part of the diff, or a file that is not in the chunk.
func Generate(ctx context.Context, p Provider, req Request, validate ValidateFunc, maxRepairs int) (Generation, error) {
	var gen Generation
	var best *ChunkResult
	req.Repairs = append([]Turn(nil), req.Repairs...)

	for attempt := 0; ; attempt++ {
		resp, err := p.Complete(ctx, req)
		if err != nil {
			return gen, err
		}
		gen.Usage = gen.Usage.Add(resp.Usage)
		gen.Model = resp.Model

		res, perr := ParseResult(resp.Text, validate)
		if resp.Truncated {
			perr = errors.Join(errors.New("the answer was cut off at the token limit: report fewer, more important findings with shorter messages"), perr)
		}
		if perr == nil {
			gen.Result, gen.Invalid = res, nil
			return gen, nil
		}
		if best == nil || len(res.Findings) > len(best.Findings) {
			best = &res
		}
		gen.Invalid = perr

		if attempt >= maxRepairs {
			gen.Result = *best
			return gen, nil
		}
		gen.Repairs++
		req.Repairs = append(req.Repairs, Turn{Assistant: resp.Text, User: repairPrompt(perr)})
	}
}

func repairPrompt(err error) string {
	var b strings.Builder
	b.WriteString("Your previous answer had these problems:\n")
	for _, line := range strings.Split(err.Error(), "\n") {
		fmt.Fprintf(&b, "- %s\n", line)
	}
	b.WriteString("\nReturn the complete corrected JSON object, with the same schema. " +
		"Only use file paths that appear after ### in the diff and line numbers from the left column " +
		"that belong to added (+) or unchanged lines. Drop any finding you cannot anchor that way.")
	return b.String()
}
