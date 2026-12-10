// Command matcher consumes vacancies.synced, scores each vacancy against the master CV with
// Claude and publishes match.approved for the ones at or above MATCH_THRESHOLD.
//
// Extra env (outside the shared config contract):
//
//	MATCH_PROMPT  path of the instructions file (default prompts/match_system.md)
//	MATCH_EFFORT  optional Claude effort: low|medium|high (default low)
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"jobpilot/internal/budget"
	"jobpilot/internal/claude"
	"jobpilot/internal/config"
	"jobpilot/internal/db"
	"jobpilot/internal/events"
	"jobpilot/internal/matching"
)

func main() {
	if err := run(); err != nil {
		slog.Error("matcher: fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(strings.ToUpper(cfg.LogLevel))); err != nil {
		level = slog.LevelInfo
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})).With("service", "matcher")
	slog.SetDefault(logger)

	if err := cfg.Require("ANTHROPIC_API_KEY"); err != nil {
		return err
	}

	promptPath := envOr("MATCH_PROMPT", "prompts/match_system.md")
	system, err := matching.LoadSystem(promptPath, cfg.ResourcesDir)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	ledger := &budget.Ledger{Pool: pool, LimitUSD: cfg.AIBudgetUSD}
	llm := claude.New(cfg.AnthropicAPIKey, ledger, cfg.AIBudgetUSD, "matcher", claude.WithLogger(logger))

	m := &matching.Matcher{
		Pool:        pool,
		LLM:         llm,
		System:      system,
		Model:       cfg.MatchModel,
		Effort:      envOr("MATCH_EFFORT", "low"),
		Threshold:   cfg.MatchThreshold,
		Concurrency: cfg.MatchConcurrency,
		Logger:      logger,
	}
	if spent, err := ledger.Spent(ctx); err == nil {
		logger.Info("matcher: starting", "model", cfg.MatchModel, "threshold", m.Threshold,
			"concurrency", m.Concurrency, "ai_spent_usd", spent, "ai_budget_usd", cfg.AIBudgetUSD)
		if spent >= cfg.AIBudgetUSD {
			logger.Error("matcher: AI BUDGET ALREADY EXHAUSTED - deliveries will fail until AI_BUDGET_USD is raised")
		}
	}

	c := &events.Consumer{
		Pool:    pool,
		Name:    events.ConsumerMatcher,
		Handler: m.Handle,
		// One event carries a whole batch; parallelism is inside Process (MATCH_CONCURRENCY).
		Concurrency: 1,
		Logger:      logger,
	}
	return c.Run(ctx)
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}
