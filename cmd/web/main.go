// Command web serves public CV downloads (/cv/{token}/{file}), the admin apply queue (/queue)
// and /healthz. It is meant to sit behind a TLS reverse proxy (see deploy/Caddyfile).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"jobpilot/internal/config"
	"jobpilot/internal/db"
	"jobpilot/internal/web"
)

func main() {
	healthcheck := flag.Bool("healthcheck", false, "probe GET /healthz on HTTP_ADDR and exit 0 (healthy) or 1; for Docker HEALTHCHECK")
	flag.Parse()
	if *healthcheck {
		os.Exit(probe(os.Getenv("HTTP_ADDR")))
	}
	if err := run(); err != nil {
		slog.Error("web: fatal", "err", err)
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
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})).With("service", "web")
	slog.SetDefault(log)

	if err := cfg.Require("ADMIN_USER", "ADMIN_PASSWORD"); err != nil {
		log.Warn("web: /queue is disabled until credentials are set", "err", err)
	}
	if cfg.PublicBaseURL == "" {
		log.Warn("web: PUBLIC_BASE_URL is empty; queue page will use relative CV links")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	srv := &web.Server{
		Pool:          pool,
		StorageDir:    cfg.StorageDir,
		PublicBaseURL: cfg.PublicBaseURL,
		AdminUser:     cfg.AdminUser,
		AdminPassword: cfg.AdminPassword,
		Logger:        log,
	}
	hs := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}

	errc := make(chan error, 1)
	go func() {
		log.Info("web: listening", "addr", cfg.HTTPAddr, "storage_dir", cfg.StorageDir)
		errc <- hs.ListenAndServe()
	}()

	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	log.Info("web: shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return hs.Shutdown(sctx)
}

// probe performs the container health check against the local listener.
func probe(addr string) int {
	if addr == "" {
		addr = ":8080"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck: bad HTTP_ADDR:", err)
		return 1
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	c := &http.Client{Timeout: 5 * time.Second}
	resp, err := c.Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck:", err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "healthcheck: status", resp.StatusCode)
		return 1
	}
	return 0
}
