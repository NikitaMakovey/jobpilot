// Command cveditor consumes cv.requested events and produces tailored one-page CV PDFs.
//
//	cveditor                      run the consumer (needs DATABASE_URL, ANTHROPIC_API_KEY)
//	cveditor -warmup              compile a sample CV once and exit (fills the tectonic cache;
//	                              run it at image build time; needs only LATEX_DIR, default assets/latex)
//	cveditor -render doc.json -out cv.pdf
//	                              render a cvrender.Document JSON to a PDF and exit (debugging)
//	cveditor -render-sample out.pdf
//	                              render the built-in fictional sample CV with LATEX_DIR
//	                              and write the PDF (smoke test of the image's LaTeX toolchain)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"jobpilot/internal/budget"
	"jobpilot/internal/claude"
	"jobpilot/internal/config"
	"jobpilot/internal/cveditor"
	"jobpilot/internal/cvrender"
	"jobpilot/internal/db"
	"jobpilot/internal/events"
)

func main() {
	warmup := flag.Bool("warmup", false, "compile a sample CV (fills the tectonic cache) and exit")
	renderPath := flag.String("render", "", "render this Document JSON file to a PDF and exit")
	outPath := flag.String("out", "cv.pdf", "output PDF for -render")
	samplePath := flag.String("render-sample", "", "render the built-in sample CV to this PDF and exit")
	flag.Parse()

	setupLogger(os.Getenv("LOG_LEVEL"))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch {
	case *warmup:
		err = runWarmup(ctx)
	case *samplePath != "":
		err = runSample(ctx, *samplePath)
	case *renderPath != "":
		err = runRender(ctx, *renderPath, *outPath)
	default:
		err = run(ctx)
	}
	if err != nil {
		slog.Error("cveditor: fatal", "err", err)
		os.Exit(1)
	}
}

func setupLogger(level string) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(strings.ToUpper(level))); err != nil {
		l = slog.LevelInfo
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l})).With("service", "cveditor"))
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// builder from env only (no DATABASE_URL needed): LATEX_DIR, TECTONIC_BIN.
func builderFromEnv(latex, tectonic string) (cvrender.Builder, error) {
	if _, err := os.Stat(filepath.Join(latex, cvrender.ClassFile)); err != nil {
		return cvrender.Builder{}, fmt.Errorf("latex resources: %w", err)
	}
	if _, err := os.Stat(filepath.Join(latex, "fonts")); err != nil {
		return cvrender.Builder{}, fmt.Errorf("latex fonts: %w", err)
	}
	if _, err := exec.LookPath(tectonic); err != nil {
		return cvrender.Builder{}, fmt.Errorf("tectonic (TECTONIC_BIN=%q): %w", tectonic, err)
	}
	return cvrender.Builder{
		Compiler: cvrender.Compiler{Bin: tectonic},
		LatexDir: latex,
		Logger:   slog.Default(),
	}, nil
}

func runWarmup(ctx context.Context) error {
	b, err := builderFromEnv(envOr("LATEX_DIR", config.DefaultLatexDir), envOr("TECTONIC_BIN", "tectonic"))
	if err != nil {
		return err
	}
	b.Compiler.Timeout = 10 * time.Minute // the first run downloads the TeX bundle
	start := time.Now()
	res, err := b.Build(ctx, cvrender.SampleDocument())
	if err != nil {
		return fmt.Errorf("warm-up compile: %w", err)
	}
	slog.Info("cveditor: warm-up done", "pages", res.Pages, "pdf_bytes", len(res.PDF), "took", time.Since(start).String())
	return nil
}

func runSample(ctx context.Context, out string) error {
	b, err := builderFromEnv(envOr("LATEX_DIR", config.DefaultLatexDir), envOr("TECTONIC_BIN", "tectonic"))
	if err != nil {
		return err
	}
	b.Compiler.Timeout = 10 * time.Minute // a cold cache downloads the TeX bundle
	start := time.Now()
	res, err := b.Build(ctx, cvrender.SampleDocument())
	if err != nil {
		return fmt.Errorf("render sample: %w", err)
	}
	if err := os.WriteFile(out, res.PDF, 0o644); err != nil {
		return err
	}
	slog.Info("cveditor: sample rendered", "out", out, "pages", res.Pages, "font_scale", res.FontScale,
		"pdf_bytes", len(res.PDF), "took", time.Since(start).String())
	return nil
}

func runRender(ctx context.Context, in, out string) error {
	b, err := builderFromEnv(envOr("LATEX_DIR", config.DefaultLatexDir), envOr("TECTONIC_BIN", "tectonic"))
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(in)
	if err != nil {
		return err
	}
	var doc cvrender.Document
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("decode %s: %w", in, err)
	}
	res, err := b.Build(ctx, doc)
	if err != nil && !errors.Is(err, cvrender.ErrTooLong) {
		return err
	}
	if len(res.PDF) > 0 {
		if werr := os.WriteFile(out, res.PDF, 0o644); werr != nil {
			return werr
		}
	}
	slog.Info("cveditor: rendered", "out", out, "pages", res.Pages, "font_scale", res.FontScale, "words", doc.WordCount(), "err", err)
	return err
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := cfg.Require("ANTHROPIC_API_KEY"); err != nil {
		return err
	}
	builder, err := builderFromEnv(cfg.LatexDir, cfg.TectonicBin)
	if err != nil {
		return err
	}
	prompts, err := cveditor.LoadPrompts(envOr("PROMPTS_DIR", "prompts"), cfg.ResourcesDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.StorageDir, 0o755); err != nil {
		return fmt.Errorf("storage dir: %w", err)
	}

	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	ledger := &budget.Ledger{Pool: pool, LimitUSD: cfg.AIBudgetUSD}
	ai := claude.New(cfg.AnthropicAPIKey, ledger, cfg.AIBudgetUSD, "cveditor", claude.WithLogger(slog.Default()))

	const maxAttempts = 3
	svc := &cveditor.Service{
		Pool:              pool,
		AI:                ai,
		Builder:           builder,
		Prompts:           prompts,
		Model:             cfg.CVModel,
		StorageDir:        cfg.StorageDir,
		MaxShortenRetries: cfg.CVMaxRetries,
		MaxAttempts:       maxAttempts,
		Effort:            os.Getenv("CV_EFFORT"),
		Logger:            slog.Default(),
	}
	if cfg.CVMaxRetries == 0 {
		svc.MaxShortenRetries = -1 // explicit 0 in env means "never shorten"
	}
	consumer := &events.Consumer{
		Pool:        pool,
		Name:        events.ConsumerCVEditor,
		Handler:     svc.Handle,
		OnDead:      svc.OnDead, // a request killed on its last attempt still reaches the user as cv.failed
		Concurrency: 1,
		MaxAttempts: maxAttempts,
		Lease:       30 * time.Minute, // generate + up to 3 shorten calls + compiles
		Logger:      slog.Default(),
	}
	slog.Info("cveditor: started", "model", cfg.CVModel, "storage", cfg.StorageDir, "tectonic", cfg.TectonicBin,
		"shorten_retries", cfg.CVMaxRetries, "budget_usd", cfg.AIBudgetUSD)
	return consumer.Run(ctx)
}
