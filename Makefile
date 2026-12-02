GO        ?= go
BIN_DIR   := bin
PKG       := ./...
LDFLAGS   := -s -w

.PHONY: all build vet test race cover lint fmt tidy run-server evals docker-build compose-up compose-down clean

all: vet lint test build

build:
	$(GO) build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/reviewbot-server ./cmd/server
	$(GO) build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/reviewbot-action ./cmd/action
	$(GO) build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/reviewbot-evals ./cmd/evals

vet:
	$(GO) vet $(PKG)

test:
	$(GO) test -race -count=1 $(PKG)

cover:
	$(GO) test -race -coverprofile=coverage.out $(PKG)
	$(GO) tool cover -func=coverage.out | tail -1

lint:
	golangci-lint run

fmt:
	golangci-lint fmt

tidy:
	$(GO) mod tidy

run-server:
	$(GO) run ./cmd/server

# Uses the real LLM provider and costs money. Set ANTHROPIC_API_KEY first.
evals:
	$(GO) run ./cmd/evals -dataset evals/dataset -out evals/results

docker-build:
	docker build --target server -t reviewbot:local .

compose-up:
	docker compose up --build -d

compose-down:
	docker compose down

clean:
	rm -rf $(BIN_DIR) coverage.out
