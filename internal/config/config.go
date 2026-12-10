// Package config loads all settings from environment variables. Shared CONTRACT for all services.
package config

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // USER_TIMEZONE works in minimal images without /usr/share/zoneinfo
)

type Config struct {
	DatabaseURL string // DATABASE_URL (required)
	LogLevel    string // LOG_LEVEL debug|info|warn|error

	// Hirify
	HirifyBaseURL     string        // HIRIFY_BASE_URL, default https://api.hirify.me
	HirifyKey         string        // HIRIFY_KEY (agent API key, Bearer)
	SearchConfigPath  string        // SEARCH_CONFIG, default config/search.json
	SyncInterval      time.Duration // SYNC_INTERVAL, default 30m
	DailyReadBudget   int           // HIRIFY_DAILY_READ_BUDGET, default 800 (hirify allows 1000/day)
	DailyRevealBudget int           // HIRIFY_DAILY_REVEAL_BUDGET, default 20
	InitSyncOnStart   bool          // INIT_SYNC_ON_START, default true (only runs if no successful init yet)

	// Claude
	AnthropicAPIKey  string  // ANTHROPIC_API_KEY
	MatchModel       string  // MATCH_MODEL, default claude-sonnet-5-5
	CVModel          string  // CV_MODEL, default claude-opus-5-5
	MatchThreshold   int     // MATCH_THRESHOLD, default 60
	AIBudgetUSD      float64 // AI_BUDGET_USD, hard cap on total spend recorded in ai_usage, default 90
	MatchConcurrency int     // MATCH_CONCURRENCY, default 4

	// Candidate resources
	// RESOURCES_DIR, default resources/private: master_cv.md (required), profile.md, goals.md,
	// reference/reference_cv*.md (optional). Samples: examples/resources.
	ResourcesDir string

	// CV rendering
	LatexDir     string // LATEX_DIR, default assets/latex (jobpilot-cv.cls + fonts/, tracked in git)
	TectonicBin  string // TECTONIC_BIN, default tectonic
	StorageDir   string // STORAGE_DIR, default data/storage (PDFs)
	CVMaxRetries int    // CV_MAX_SHORTEN_RETRIES, default 3

	// Telegram
	TelegramToken  string // TELEGRAM_BOT_TOKEN
	TelegramChatID int64  // TELEGRAM_CHAT_ID: the only chat the bot talks to / accepts input from
	UserTimezone   string // USER_TIMEZONE: IANA name (e.g. Europe/Berlin), default UTC; times in Telegram
	// Location is UserTimezone loaded with time.LoadLocation (tzdata is embedded).
	Location *time.Location

	// Web (public CV download + queue page)
	HTTPAddr      string // HTTP_ADDR, default :8080
	PublicBaseURL string // PUBLIC_BASE_URL, e.g. https://jobs.example.com (used in links sent to Telegram)
	AdminUser     string // ADMIN_USER (basic auth for /queue)
	AdminPassword string // ADMIN_PASSWORD
}

// Load reads the environment. Malformed values and values out of range are errors (all of
// them are reported at once) so a typo never silently falls back to a default — in particular
// the AI spending cap.
func Load() (*Config, error) {
	p := &parser{}
	c := &Config{
		DatabaseURL:       os.Getenv("DATABASE_URL"),
		LogLevel:          strings.ToLower(env("LOG_LEVEL", "info")),
		HirifyBaseURL:     strings.TrimRight(env("HIRIFY_BASE_URL", "https://api.hirify.me"), "/"),
		HirifyKey:         os.Getenv("HIRIFY_KEY"),
		SearchConfigPath:  env("SEARCH_CONFIG", "config/search.json"),
		SyncInterval:      p.duration("SYNC_INTERVAL", 30*time.Minute),
		DailyReadBudget:   p.int("HIRIFY_DAILY_READ_BUDGET", 800),
		DailyRevealBudget: p.int("HIRIFY_DAILY_REVEAL_BUDGET", 20),
		InitSyncOnStart:   p.bool("INIT_SYNC_ON_START", true),
		AnthropicAPIKey:   os.Getenv("ANTHROPIC_API_KEY"),
		MatchModel:        env("MATCH_MODEL", "claude-sonnet-5-5"),
		CVModel:           env("CV_MODEL", "claude-opus-5-5"),
		MatchThreshold:    p.int("MATCH_THRESHOLD", 60),
		AIBudgetUSD:       p.float("AI_BUDGET_USD", 90),
		MatchConcurrency:  p.int("MATCH_CONCURRENCY", 4),
		ResourcesDir:      env("RESOURCES_DIR", "resources/private"),
		LatexDir:          env("LATEX_DIR", DefaultLatexDir),
		TectonicBin:       env("TECTONIC_BIN", "tectonic"),
		StorageDir:        env("STORAGE_DIR", "data/storage"),
		CVMaxRetries:      p.int("CV_MAX_SHORTEN_RETRIES", 3),
		TelegramToken:     os.Getenv("TELEGRAM_BOT_TOKEN"),
		TelegramChatID:    p.int64("TELEGRAM_CHAT_ID", 0),
		UserTimezone:      strings.TrimSpace(env("USER_TIMEZONE", "UTC")),
		HTTPAddr:          env("HTTP_ADDR", ":8080"),
		PublicBaseURL:     strings.TrimRight(os.Getenv("PUBLIC_BASE_URL"), "/"),
		AdminUser:         os.Getenv("ADMIN_USER"),
		AdminPassword:     os.Getenv("ADMIN_PASSWORD"),
	}
	if c.DatabaseURL == "" {
		p.errs = append(p.errs, "DATABASE_URL is required")
	}
	c.Location = p.location("USER_TIMEZONE", c.UserTimezone)
	c.validate(p)
	if len(p.errs) > 0 {
		return nil, fmt.Errorf("invalid configuration: %s", strings.Join(p.errs, "; "))
	}
	return c, nil
}

// DefaultLatexDir holds the public CV template (jobpilot-cv.cls, a modified Awesome CV, LPPL) and Roboto fonts.
const DefaultLatexDir = "assets/latex"

// Limits enforced by Load.
const (
	MaxDailyReadBudget   = 1000 // Hirify: 1000 vacancy opens per day
	MaxDailyRevealBudget = 200  // Hirify: 200 contact reveals per day
	MinSyncInterval      = time.Minute
)

func (c *Config) validate(p *parser) {
	check := func(ok bool, format string, args ...any) {
		if !ok {
			p.errs = append(p.errs, fmt.Sprintf(format, args...))
		}
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		check(false, "LOG_LEVEL: %q is not one of debug|info|warn|error", c.LogLevel)
	}
	check(c.SyncInterval >= MinSyncInterval, "SYNC_INTERVAL: %s is below the minimum %s", c.SyncInterval, MinSyncInterval)
	check(c.DailyReadBudget > 0 && c.DailyReadBudget <= MaxDailyReadBudget,
		"HIRIFY_DAILY_READ_BUDGET: %d is out of range 1..%d", c.DailyReadBudget, MaxDailyReadBudget)
	check(c.DailyRevealBudget >= 0 && c.DailyRevealBudget <= MaxDailyRevealBudget,
		"HIRIFY_DAILY_REVEAL_BUDGET: %d is out of range 0..%d", c.DailyRevealBudget, MaxDailyRevealBudget)
	check(c.MatchThreshold > 0 && c.MatchThreshold <= 100, "MATCH_THRESHOLD: %d is out of range 1..100", c.MatchThreshold)
	check(c.AIBudgetUSD > 0 && c.AIBudgetUSD < 100000, "AI_BUDGET_USD: %g must be a positive amount in USD", c.AIBudgetUSD)
	check(c.MatchConcurrency >= 1 && c.MatchConcurrency <= 32, "MATCH_CONCURRENCY: %d is out of range 1..32", c.MatchConcurrency)
	check(c.CVMaxRetries >= -1 && c.CVMaxRetries <= 10, "CV_MAX_SHORTEN_RETRIES: %d is out of range -1..10", c.CVMaxRetries)
}

// parser reads typed env vars and collects every parse error instead of using the default.
type parser struct{ errs []string }

func (p *parser) fail(k, v, want string) {
	p.errs = append(p.errs, fmt.Sprintf("%s: invalid %s %q", k, want, v))
}

func (p *parser) int(k string, def int) int {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		p.fail(k, v, "integer")
		return def
	}
	return n
}

func (p *parser) int64(k string, def int64) int64 {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		p.fail(k, v, "integer")
		return def
	}
	return n
}

func (p *parser) float(k string, def float64) float64 {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		p.fail(k, v, "number (use a dot, no currency sign)")
		return def
	}
	return n
}

func (p *parser) bool(k string, def bool) bool {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		p.fail(k, v, "boolean (true|false)")
		return def
	}
	return b
}

// location loads an IANA time zone name ("UTC", "Europe/Berlin", "America/New_York").
func (p *parser) location(k, name string) *time.Location {
	if name == "" {
		name = "UTC"
	}
	loc, err := time.LoadLocation(name)
	if err != nil || strings.EqualFold(name, "Local") {
		p.fail(k, name, "IANA time zone (e.g. UTC, Europe/Berlin, America/New_York)")
		return time.UTC
	}
	return loc
}

func (p *parser) duration(k string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		p.fail(k, v, "duration (e.g. 30m, 1h)")
		return def
	}
	return d
}

// Require returns an error naming every empty variable among the given names.
func (c *Config) Require(names ...string) error {
	vals := map[string]bool{
		"HIRIFY_KEY":         c.HirifyKey != "",
		"ANTHROPIC_API_KEY":  c.AnthropicAPIKey != "",
		"TELEGRAM_BOT_TOKEN": c.TelegramToken != "",
		"TELEGRAM_CHAT_ID":   c.TelegramChatID != 0,
		"PUBLIC_BASE_URL":    c.PublicBaseURL != "",
		"ADMIN_USER":         c.AdminUser != "",
		"ADMIN_PASSWORD":     c.AdminPassword != "",
	}
	var missing []string
	for _, n := range names {
		if ok, known := vals[n]; known && !ok {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required env: %s", strings.Join(missing, ", "))
	}
	return nil
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
