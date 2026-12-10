// Command sender runs the Telegram bot (long polling) and the "sender" event consumer:
// vacancy cards, CV review loop, apply queue messages and bot commands.
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"jobpilot/internal/config"
	"jobpilot/internal/db"
	"jobpilot/internal/events"
	"jobpilot/internal/hirify"
	"jobpilot/internal/telegram"
)

func main() {
	if err := run(); err != nil {
		slog.Error("sender: fatal", "err", err)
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
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})).With("service", "sender")
	slog.SetDefault(log)

	if err := cfg.Require("TELEGRAM_BOT_TOKEN", "TELEGRAM_CHAT_ID"); err != nil {
		return err
	}
	if cfg.PublicBaseURL == "" {
		log.Warn("sender: PUBLIC_BASE_URL is empty; public CV links will be omitted")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	var rev telegram.Revealer
	if cfg.HirifyKey != "" {
		rev = hirify.New(cfg.HirifyBaseURL, cfg.HirifyKey, hirify.WithLogger(log))
	} else {
		log.Warn("sender: HIRIFY_KEY is empty; contacts cannot be revealed on accept")
	}

	var svc *telegram.Service
	b, err := bot.New(cfg.TelegramToken,
		bot.WithDefaultHandler(func(ctx context.Context, _ *bot.Bot, u *models.Update) { svc.HandleUpdate(ctx, u) }),
		bot.WithAllowedUpdates(bot.AllowedUpdates{"message", "callback_query"}),
		bot.WithErrorsHandler(func(err error) { log.Warn("telegram: polling error", "err", err) }),
	)
	if err != nil {
		return err // never includes the token
	}
	svc = telegram.New(pool, &telegram.BotMessenger{Bot: b, Logger: log}, rev, telegram.Config{
		ChatID:            cfg.TelegramChatID,
		PublicBaseURL:     cfg.PublicBaseURL,
		StorageDir:        cfg.StorageDir,
		Location:          cfg.Location,
		AIBudgetUSD:       cfg.AIBudgetUSD,
		MatchThreshold:    cfg.MatchThreshold,
		DailyReadBudget:   cfg.DailyReadBudget,
		DailyRevealBudget: cfg.DailyRevealBudget,
	}, log)

	setupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	// Long polling does not work while a webhook is set; keep pending updates.
	if _, err := b.DeleteWebhook(setupCtx, &bot.DeleteWebhookParams{}); err != nil {
		log.Warn("telegram: delete webhook", "err", err)
	}
	if _, err := b.SetMyCommands(setupCtx, &bot.SetMyCommandsParams{Commands: telegram.BotCommands}); err != nil {
		log.Warn("telegram: set commands", "err", err)
	}
	cancel()

	consumer := &events.Consumer{
		Pool:        pool,
		Name:        events.ConsumerSender,
		Handler:     svc.HandleEvent,
		Concurrency: 1, // keep message order per chat
		Logger:      log,
	}

	var wg sync.WaitGroup
	errc := make(chan error, 1)
	wg.Add(2)
	go func() {
		defer wg.Done()
		log.Info("sender: polling telegram", "chat_id", cfg.TelegramChatID)
		b.Start(ctx) // blocks until ctx is cancelled
	}()
	go func() {
		defer wg.Done()
		if err := consumer.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			errc <- err
			stop()
		}
	}()
	wg.Wait()
	select {
	case err := <-errc:
		return err
	default:
	}
	log.Info("sender: stopped")
	return nil
}
