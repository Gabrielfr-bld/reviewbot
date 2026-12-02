# syntax=docker/dockerfile:1

# ---- build -----------------------------------------------------------------
FROM golang:1.27.4-alpine AS build
WORKDIR /src

# Dependencies first so they are cached until go.mod/go.sum change.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/...

# ---- server: the GitHub App (non-root) --------------------------------------
FROM gcr.io/distroless/static-debian12:nonroot AS server
COPY --from=build /out/server /usr/local/bin/reviewbot-server
COPY --from=build /out/evals /usr/local/bin/reviewbot-evals
COPY evals/dataset /evals/dataset
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/reviewbot-server"]

# ---- action: the GitHub Action (last stage, so `image: Dockerfile` builds it).
# Docker actions must run as root to write to the files the runner mounts
# (GITHUB_OUTPUT, GITHUB_STEP_SUMMARY).
FROM gcr.io/distroless/static-debian12 AS action
COPY --from=build /out/action /usr/local/bin/reviewbot-action
ENTRYPOINT ["/usr/local/bin/reviewbot-action"]
