// Command server runs reviewbot as a GitHub App that receives webhooks.
//
// Configuration comes from the environment:
//
//	GITHUB_APP_ID                 numeric App ID (required)
//	GITHUB_APP_PRIVATE_KEY        PEM contents, or
//	GITHUB_APP_PRIVATE_KEY_PATH   path to the PEM file (one is required)
//	GITHUB_WEBHOOK_SECRET         webhook secret (required)
//	GITHUB_APP_SLUG               App slug; comments by "<slug>[bot]" are trusted as state
//	GITHUB_API_URL                API base URL (GitHub Enterprise); default https://api.github.com
//	ANTHROPIC_API_KEY             Claude API key
//	PORT                          listen port, default 8080
//	WORKERS                       concurrent PR reviews, default 2
//	QUEUE_SIZE                    pending reviews before 503, default 100
//	REVIEW_TIMEOUT                per-PR timeout, default 10m
//	LOG_FORMAT, LOG_LEVEL         json|text, debug|info|warn|error
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/Gabrielfr-bld/reviewbot/internal/github"
	"github.com/Gabrielfr-bld/reviewbot/internal/llm"
	"github.com/Gabrielfr-bld/reviewbot/internal/logging"
	"github.com/Gabrielfr-bld/reviewbot/internal/metrics"
	"github.com/Gabrielfr-bld/reviewbot/internal/review"
	"github.com/Gabrielfr-bld/reviewbot/internal/server"
)

func main() {
	log := logging.New(os.Stderr, os.Getenv("LOG_FORMAT"), os.Getenv("LOG_LEVEL"))
	slog.SetDefault(log)
	if err := run(log); err != nil {
		log.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	appID, err := strconv.ParseInt(os.Getenv("GITHUB_APP_ID"), 10, 64)
	if err != nil {
		return errors.New("GITHUB_APP_ID must be set to the numeric App ID")
	}
	keyPEM := []byte(os.Getenv("GITHUB_APP_PRIVATE_KEY"))
	if len(keyPEM) == 0 {
		path := os.Getenv("GITHUB_APP_PRIVATE_KEY_PATH")
		if path == "" {
			return errors.New("set GITHUB_APP_PRIVATE_KEY or GITHUB_APP_PRIVATE_KEY_PATH")
		}
		if keyPEM, err = os.ReadFile(path); err != nil { //nolint:gosec // path comes from the operator
			return fmt.Errorf("read private key: %w", err)
		}
	}
	key, err := github.ParsePrivateKey(keyPEM)
	if err != nil {
		return err
	}
	secret := os.Getenv("GITHUB_WEBHOOK_SECRET")
	if secret == "" {
		return errors.New("GITHUB_WEBHOOK_SECRET must be set")
	}
	apiURL := envOr("GITHUB_API_URL", github.DefaultBaseURL)
	botLogin := ""
	if slug := os.Getenv("GITHUB_APP_SLUG"); slug != "" {
		botLogin = slug + "[bot]"
	} else {
		log.Warn("GITHUB_APP_SLUG not set: state markers from any author will be trusted")
	}

	m := metrics.New()
	providers, err := buildProviders(m)
	if err != nil {
		return err
	}
	tokens := &github.InstallationTokens{AppID: appID, Key: key, BaseURL: apiURL}
	httpClient := &http.Client{Timeout: 60 * time.Second}

	srv := &server.Server{
		Secret: []byte(secret),
		Runner: &review.Runner{
			Engine: &review.Engine{Providers: providers, Logger: log, Observer: m},
			Logger: log,
		},
		Platform: func(j server.Job) review.Platform {
			return &github.PullRequest{
				Client:   &github.Client{BaseURL: apiURL, HTTP: httpClient, Auth: tokens.For(j.InstallationID), UserAgent: "reviewbot-app"},
				Owner:    j.Owner,
				Repo:     j.Repo,
				Number:   j.Number,
				BotLogin: botLogin,
				Logger:   log,
			}
		},
		Metrics:       m,
		Logger:        log,
		Workers:       envInt("WORKERS", 2),
		QueueSize:     envInt("QUEUE_SIZE", 100),
		ReviewTimeout: envDuration("REVIEW_TIMEOUT", 10*time.Minute),
	}
	srv.Start()

	httpSrv := &http.Server{
		Addr:              ":" + envOr("PORT", "8080"),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errCh := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", httpSrv.Addr)
		errCh <- httpSrv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		log.Warn("http shutdown", "err", err)
	}
	return srv.Stop(shutdownCtx)
}

func buildProviders(m *metrics.Metrics) (map[string]llm.Provider, error) {
	opts := llm.FactoryOptions{
		AnthropicAPIKey: os.Getenv("ANTHROPIC_API_KEY"),
		Timeout:         5 * time.Minute,
		Retry:           llm.DefaultRetryPolicy(),
	}
	opts.Retry.OnRetry = m.OnRetry
	providers := map[string]llm.Provider{}
	for _, name := range []string{"anthropic", "mock"} {
		p, err := llm.NewProvider(name, opts)
		if err != nil {
			return nil, err
		}
		providers[name] = p
	}
	return providers, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(key)); err == nil && n > 0 {
		return n
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(key)); err == nil && d > 0 {
		return d
	}
	return def
}
