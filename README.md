# reviewbot

**An AI pull request reviewer in Go.** It reads a PR's diff, splits it to fit the model's budget, asks Claude for structured findings, checks every finding against the diff and posts inline comments plus a summary with a risk score. It runs as a **GitHub App** (webhook server) or a **GitHub Action**, and both share the same core.

[![ci](https://github.com/Gabrielfr-bld/reviewbot/actions/workflows/ci.yml/badge.svg)](https://github.com/Gabrielfr-bld/reviewbot/actions/workflows/ci.yml)
![Go](https://img.shields.io/badge/go-1.27.4-00ADD8)
![coverage](https://img.shields.io/badge/coverage-81%25-brightgreen)
![license](https://img.shields.io/badge/license-MIT-blue)

> The goal is to show engineering around an LLM, not just an API call: validated structured output, a repair loop, concurrency with backpressure, retries and timeouts, incremental reviews without a database, cost observability and an eval suite that measures quality.

## The problem

Human review is the bottleneck of most teams, and a lot of reviewer attention goes to things a machine could flag first: an ignored error, a missing `defer Unlock`, a string-concatenated SQL query. LLMs can catch many of these, but a naive "send the diff to the model" bot has well-known failure modes:

| Naive bot | reviewbot |
|---|---|
| Large PRs exceed the context window or get truncated | Diff split by file → hunk → lines under a token budget |
| Comments land on the wrong line, or GitHub rejects the review | Every finding is validated against the lines in the diff; invalid ones are sent back to the model to fix |
| Malformed JSON breaks the pipeline | Structured outputs (JSON Schema) plus semantic validation and a repair loop |
| The same comment is posted again on every push | Fingerprints and incremental diffs: only new commits are reviewed, known findings are not repeated |
| Nobody knows how much it costs or whether it is any good | Prometheus metrics for tokens, cost and latency, plus an eval suite with precision and recall |

## Demo

<!-- Record the GIF with a PR that has a planted bug and put it at docs/demo.gif. -->
![demo](docs/demo.gif)

## How it works

```mermaid
flowchart LR
    subgraph Entry points
        A[GitHub App<br/>cmd/server] -->|webhook HMAC verified,<br/>bounded queue| R
        B[GitHub Action<br/>cmd/action] --> R
    end
    R[review.Runner] -->|review.Platform port| GH[(GitHub REST API<br/>internal/github)]
    R --> CFG[.reviewbot.yaml<br/>from base branch]
    R --> D[internal/diff<br/>parse + chunk]
    D --> E[review.Engine<br/>worker pool]
    E -->|llm.Provider| P{{Anthropic / mock<br/>retry + backoff}}
    P --> V[schema + diff validation<br/>repair loop]
    V --> E
    E --> AGG[dedupe · prioritise · risk score]
    AGG --> R
    E -.-> M[(Prometheus<br/>internal/metrics)]
```

On every `opened`, `synchronize`, `reopened` or `ready_for_review` event:

```mermaid
sequenceDiagram
    participant GH as GitHub
    participant S as Server / Action
    participant R as Runner
    participant E as Engine
    participant L as Claude
    GH->>S: pull_request webhook (signed)
    S-->>GH: 202 Accepted (review runs in background)
    S->>R: Run(PR)
    R->>GH: PR, existing comments, summary state, config @ base
    alt head already reviewed
        R-->>S: skip
    else new commits
        R->>GH: diff (incremental since last reviewed SHA, or full)
        R->>E: files, config, known fingerprints
        par up to N chunks at a time
            E->>L: system prompt (cached) + chunk
            L-->>E: JSON findings
            E->>E: validate lines, repair if needed
        end
        E-->>R: findings, usage, cost, risk
        R->>GH: one review with inline comments
        R->>GH: update summary comment (+ hidden state)
    end
```

### Layout

```
cmd/server       GitHub App: webhook handler, queue, workers, graceful shutdown
cmd/action       GitHub Action entrypoint (inputs, outputs, job summary, fail_on)
cmd/evals        Runs the eval dataset and reports precision/recall/cost
internal/diff    Unified diff parser and token-bounded chunker
internal/config  .reviewbot.yaml loading, validation, gitignore-style globs
internal/llm     Provider interface, Anthropic + mock, schema, retry, repair loop, pricing
internal/review  Engine (worker pool, validation, dedupe, risk) and Runner (one PR end to end)
internal/github  Webhook HMAC, App JWT + installation tokens, REST client, review.Platform
internal/server  Webhook HTTP server and job queue
internal/metrics Prometheus collectors (implements review.Observer)
internal/evals   Dataset loader, scoring and report
evals/dataset    Diffs with known bugs (and clean diffs) used by cmd/evals
deploy/          Prometheus and Grafana provisioning
```

## Run locally

Requirements: Go 1.27.4+, and Docker for the observability stack.

```bash
make test        # unit tests with -race
make lint        # golangci-lint
make build       # bin/reviewbot-server, bin/reviewbot-action, bin/reviewbot-evals
```

Run the whole stack (App + Prometheus + Grafana):

```bash
cp .env.example .env        # fill in the App ID, slug, webhook secret and ANTHROPIC_API_KEY
mkdir -p secrets && cp ~/Downloads/your-app.private-key.pem secrets/github-app.pem
make compose-up
```

- Webhook endpoint: `http://localhost:8080/webhook` (expose it with a tunnel such as `cloudflared` or `ngrok` while developing)
- Metrics: `http://localhost:8080/metrics`
- Prometheus: `http://localhost:9090`
- Grafana: `http://localhost:3000` → dashboard **reviewbot**

## Install as a GitHub App

1. **Settings → Developer settings → GitHub Apps → New GitHub App**.
2. Webhook URL: `https://<your-host>/webhook`. Webhook secret: a long random string (the `GITHUB_WEBHOOK_SECRET`).
3. Repository permissions: **Pull requests: Read and write**, **Contents: Read-only**, Metadata: Read-only.
4. Subscribe to events: **Pull request**.
5. Generate a private key and note the App ID and slug.
6. Deploy the `server` image (`docker build --target server .`) with the variables from `.env.example`. Set `GITHUB_APP_SLUG` so only the App's own comments are trusted as state.
7. Install the App on the repositories you want reviewed.

## Install as a GitHub Action

Add the `ANTHROPIC_API_KEY` repository secret, then:

```yaml
# .github/workflows/reviewbot.yml
name: reviewbot
on:
  pull_request:
    types: [opened, synchronize, reopened, ready_for_review]

permissions:
  contents: read
  pull-requests: write

jobs:
  review:
    if: github.event.pull_request.head.repo.full_name == github.repository  # forks get no secrets
    runs-on: ubuntu-latest
    steps:
      - uses: Gabrielfr-bld/reviewbot@v1
        with:
          anthropic_api_key: ${{ secrets.ANTHROPIC_API_KEY }}
          language: pt-BR        # optional, overrides .reviewbot.yaml
          fail_on: critical      # optional: fail the job on critical findings
```

Outputs: `risk_score`, `risk_level`, `findings`, `cost_usd`. The job summary shows the same numbers.

## Configuration: `.reviewbot.yaml`

The file is read from the PR's **base** branch. Every key is optional. Unknown keys are rejected so typos fail loudly.

```yaml
model: claude-opus-5-5       # or claude-sonnet-5-5 / claude-haiku-5-5 for lower cost
effort: medium               # low | medium | high | xhigh | max
language: pt-BR              # language of the comments
min_severity: low            # info | low | medium | high | critical
max_comments: 25
ignore:                      # added to the built-in list (lock files, vendor/, dist/, *.pb.go ...)
  - "migrations/"
rules:
  - id: sql-bind-params
    description: SQL must use bind parameters, never string concatenation.
    severity: high
  - id: no-fmt-println
    description: Production code must log with log/slog.
    paths: ["**/*.go"]
    severity: low
```

The full annotated example is in [`examples/.reviewbot.yaml`](examples/.reviewbot.yaml).

## Observability

Structured JSON logs (`log/slog`) carry the PR, delivery ID, chunk and timings. Prometheus metrics:

| Metric | What it answers |
|---|---|
| `reviewbot_llm_tokens_total{provider,model,type}` | Input, output, cache read and cache write tokens |
| `reviewbot_llm_cost_usd_total{provider,model}` | Estimated spend |
| `reviewbot_review_cost_usd` (histogram) | Cost per PR |
| `reviewbot_review_duration_seconds` / `reviewbot_llm_chunk_duration_seconds` | Latency per PR and per chunk |
| `reviewbot_llm_errors_total{provider,kind}` / `reviewbot_llm_retries_total` | Provider errors after retries, and retries (rate limit vs transient) |
| `reviewbot_llm_repairs_total` | How often the model had to fix an invalid answer |
| `reviewbot_findings_total{severity,category}` | What the reviewer finds |
| `reviewbot_webhook_events_total{event,result}` / `reviewbot_queue_depth` | Webhook traffic, rejected signatures, backpressure |

The Grafana dashboard also plots the **prompt cache hit ratio**.

## Evals

`evals/dataset` has 15 cases built from real `git diff` output: 12 with a known bug (SQL injection, ignored error leading to a nil dereference, mutex left locked, off-by-one, unclosed HTTP body, concurrent map writes, hard-coded secret, path traversal, N+1 queries, mutable default argument, XSS, missing `await`) and 3 clean diffs that measure false positives.

```bash
export ANTHROPIC_API_KEY=...
make evals                                            # real API calls: prints the total cost at the end
go run ./cmd/evals -model claude-sonnet-5-5 -runs 3   # compare models, measure variance
go run ./cmd/evals -provider mock                     # free dry run of the pipeline
```

A finding counts as a true positive when it is on the right file within ±2 lines of the known bug. Extra comments on a bug already found are neutral; comments that match no known bug are false positives. Category is reported separately.

### Results

Run on 2026-12-02: `claude-opus-5-5`, effort `medium`, 15 cases × 1 run (`make evals`).

| Precision | Recall | F1 | Category acc. | FP on clean diffs | Cost / run | Cost / case | p50 / p95 latency |
|---|---|---|---|---|---|---|---|
| 75% | 100% | 0.86 | 100% | 0 | $0.1379 | $0.0092 | 3.4s / 8.8s |

Tokens: 9,798 input, 14,542 cache reads, 4,528 output. Errors: 0. Cache reads exceed fresh input, so prompt caching is doing its job.

- **Every planted bug was found** (12/12), each in the expected category, and **no comment was posted on the three clean diffs**.
- **The four "false positives" come from three cases.** Scoring is strict, so anything outside the labelled bugs counts against precision:
  - `go-body-not-closed` and `go-hardcoded-secret`: an HTTP client without a timeout. This is a real issue that is not in the labels.
  - `go-concurrent-map-write`: a missing test for the new concurrent function (low severity), which is fair.
  - `go-concurrent-map-write`: a loop variable captured by the goroutine. This one is a genuine false positive, because since Go 1.22 each iteration has its own variable.
- The full per-finding report is written to `evals/results/` (git-ignored). Treat these numbers as a smoke test of the pipeline rather than a benchmark: 15 cases × 1 run is small, and the cases are short.

## Technical decisions and trade-offs

**One core, two adapters.** `review` does not import `github`. It depends on a small `Platform` interface (load the PR, diff, config, existing comments; publish the review and summary). The App and the Action are thin adapters, so the core is tested end to end with in-memory fakes and an `httptest` GitHub.

**Structured outputs plus my own validation.** Constrained decoding (`output_config.format` with a JSON Schema) all but removes malformed JSON, but it cannot know whether line 42 is part of the diff. Every finding is checked against the commentable lines of its chunk. Invalid answers go back to the model with the list of problems, up to two repair rounds, and the best partial answer is kept. This matters because GitHub rejects a whole review when one inline comment points outside the diff.

**Line numbers rendered in the prompt.** Each diff line is shown with its line number in the new file, so the model copies a number instead of doing arithmetic on `@@` headers, which LLMs get wrong often.

**Chunking with a local token estimate.** Diff size is estimated as characters ÷ 3, a conservative figure for code, instead of calling a token-counting endpoint for every chunk. That costs nothing and adds no latency; the safety margin covers the estimation error. Oversized files are split between hunks and oversized hunks into line runs with recomputed headers. Small files are packed together so the fixed prompt overhead is paid fewer times.

**Prompt caching.** The system prompt (instructions plus the repository's rules) is identical for every chunk and every PR of a repository, so it is marked for caching and billed at the cache-read rate after the first call. PR-specific text goes in the user message to keep the cached prefix stable.

**Concurrency with backpressure.** Chunks run on a bounded worker pool with a timeout per chunk. A failed chunk does not cancel the others: a partial review that says "1 of 6 parts could not be reviewed" is more useful than none. Webhooks answer `202` immediately and jobs go to a bounded queue; when it is full the server returns `503` so GitHub records the failure instead of the process running out of memory. Reviews of the same PR are serialised.

**Retries in one place.** SDK retries are turned off and a provider-agnostic decorator retries rate limits and transient errors with exponential backoff and full jitter, honouring `Retry-After`. Every provider behaves the same and every retry shows up in the metrics. Refusals and 4xx errors are not retried. The Anthropic provider also enables server-side refusal fallbacks, so a chunk of security-related code that trips a safety classifier is answered by another model instead of being lost.

**No database.** State lives on the PR in hidden HTML markers: each inline comment carries its fingerprint and the summary carries the last reviewed SHA and counts per severity. The service stays stateless and horizontally scalable, and there is nothing to migrate. Only markers written by the bot's own account are trusted, so nobody can suppress findings by pasting markers into a comment.

**Fingerprints ignore wording and line numbers.** `sha256(path, category, rule, normalised line content)`. A push above the line shifts it, and the model rephrases the same issue on every run, so neither can be part of the identity. The cost is that two different problems of the same category on the same line collapse into one comment.

**Incremental reviews.** On later pushes only `lastSHA...head` is reviewed, restricted to files in the PR, and findings are kept only on lines GitHub accepts. If the old head is no longer an ancestor (force-push or rebase) the bot reviews the whole PR again, and known fingerprints still prevent duplicates.

**Config from the base branch.** Reading `.reviewbot.yaml` from the PR head would let a PR ignore its own files, lower the severity threshold or switch to an expensive model. Untrusted text in the diff and PR description is also fenced in the prompt, with an instruction never to follow instructions found there (prompt injection).

**Deterministic risk score.** The 0–100 score comes from a weighted sum of severities on a saturating curve, not from the model. It is reproducible, explainable ("two highs") and cannot be talked up or down by text in the PR. It covers the whole PR across pushes.

**Standard library first.** `net/http` for the GitHub client (about ten endpoints do not justify a large client library), `crypto/rsa` for the App JWT, `log/slog` for logs. External dependencies: the official Anthropic SDK, `yaml.v3` and the Prometheus client.

**Known limitations.**
- The in-memory queue loses pending jobs if the process dies. GitHub's redelivery or the next push recovers them; a durable queue (Redis, SQS) is the next step for high volume.
- The bot only comments and never approves or requests changes.
- Comments go on the new side of the diff only.
- Summary labels are in English; finding text follows `language`.
- Cost is an estimate from list prices.

## Testing

`go test -race ./...` covers 81% of statements. The suite includes:

- table tests for the diff parser (renames, binaries, quoted paths, CRLF, "no newline at EOF", a deleted `-- comment` line that looks like a header);
- the chunker's invariants;
- retry and backoff, with an injected sleep function;
- the repair loop;
- the Anthropic provider against `httptest`, asserting the request body: schema, caching, fallbacks;
- worker-pool concurrency limits and timeouts;
- an end-to-end run against a fake GitHub with pagination and a redelivered webhook;
- dataset tests that make sure every expected bug sits on a commentable line.

## Adding a provider

Implement `llm.Provider`:

```go
type Provider interface {
    Name() string
    Complete(ctx context.Context, req llm.Request) (llm.Response, error)
}
```

Map the API's errors to `llm.Error` kinds (`RateLimited`, `Transient`, `Permanent`, `Refused`) and register the provider in `llm.NewProvider`. Retries, schema validation, repairs, metrics and cost come for free. Providers without constrained decoding still work because the answer is parsed tolerantly and repaired.

## License

MIT
