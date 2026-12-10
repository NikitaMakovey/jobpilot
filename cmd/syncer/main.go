// Command syncer pulls vacancies from Hirify into Postgres (init backfill, periodic and manual
// syncs) and publishes vacancies.synced for the matcher.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"jobpilot/internal/config"
	"jobpilot/internal/db"
	"jobpilot/internal/hirify"
	"jobpilot/internal/syncer"
)

func main() {
	if err := run(); err != nil {
		slog.Error("syncer: fatal", "err", err)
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
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})).With("service", "syncer")
	slog.SetDefault(logger)

	if err := cfg.Require("HIRIFY_KEY"); err != nil {
		return err
	}
	search, err := syncer.LoadSearchConfig(cfg.SearchConfigPath)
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

	s := &syncer.Syncer{
		Pool:            pool,
		Hirify:          hirify.New(cfg.HirifyBaseURL, cfg.HirifyKey, hirify.WithLogger(logger)),
		Search:          search,
		DailyReadBudget: cfg.DailyReadBudget,
		Interval:        cfg.SyncInterval,
		InitOnStart:     cfg.InitSyncOnStart,
		Logger:          logger,
	}
	logger.Info("syncer: starting", "interval", cfg.SyncInterval.String(), "read_budget", cfg.DailyReadBudget,
		"init_on_start", cfg.InitSyncOnStart, "init_period", search.InitPeriod,
		"periodic_period", search.PeriodicPeriod, "init_lookback_days", search.InitLookbackDays)
	if err := s.Run(ctx); err != nil {
		return err
	}
	logger.Info("syncer: stopped")
	return nil
}
