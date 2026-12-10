package config

import (
	"strings"
	"testing"
	"time"
)

var allVars = []string{
	"DATABASE_URL", "LOG_LEVEL", "SYNC_INTERVAL", "HIRIFY_DAILY_READ_BUDGET", "HIRIFY_DAILY_REVEAL_BUDGET",
	"INIT_SYNC_ON_START", "MATCH_THRESHOLD", "AI_BUDGET_USD", "MATCH_CONCURRENCY", "CV_MAX_SHORTEN_RETRIES",
	"TELEGRAM_CHAT_ID", "USER_TIMEZONE", "LATEX_DIR",
}

func TestLoad(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr []string // substrings; empty = success
		check   func(t *testing.T, c *Config)
	}{
		{
			name: "defaults",
			env:  map[string]string{},
			check: func(t *testing.T, c *Config) {
				if c.AIBudgetUSD != 90 || c.SyncInterval != 30*time.Minute || c.DailyReadBudget != 800 || c.MatchThreshold != 60 {
					t.Fatalf("unexpected defaults: %+v", c)
				}
				if c.UserTimezone != "UTC" || c.Location != time.UTC || c.LatexDir != "assets/latex" {
					t.Fatalf("unexpected defaults: tz=%q loc=%v latex=%q", c.UserTimezone, c.Location, c.LatexDir)
				}
			},
		},
		{
			name: "valid overrides",
			env: map[string]string{"AI_BUDGET_USD": " 20.5 ", "SYNC_INTERVAL": "15m", "HIRIFY_DAILY_READ_BUDGET": "1000",
				"TELEGRAM_CHAT_ID": "-1001234567890", "LOG_LEVEL": "DEBUG", "CV_MAX_SHORTEN_RETRIES": "-1"},
			check: func(t *testing.T, c *Config) {
				if c.AIBudgetUSD != 20.5 || c.SyncInterval != 15*time.Minute || c.DailyReadBudget != 1000 ||
					c.TelegramChatID != -1001234567890 || c.LogLevel != "debug" || c.CVMaxRetries != -1 {
					t.Fatalf("unexpected: %+v", c)
				}
			},
		},
		{
			name: "user timezone",
			env:  map[string]string{"USER_TIMEZONE": " Europe/Berlin ", "LATEX_DIR": "/opt/latex"},
			check: func(t *testing.T, c *Config) {
				at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC).In(c.Location)
				if c.UserTimezone != "Europe/Berlin" || at.Hour() != 13 || c.LatexDir != "/opt/latex" {
					t.Fatalf("tz=%q loc=%v hour=%d latex=%q", c.UserTimezone, c.Location, at.Hour(), c.LatexDir)
				}
			},
		},
		{name: "bad timezone", env: map[string]string{"USER_TIMEZONE": "UTC+7"}, wantErr: []string{"USER_TIMEZONE", `"UTC+7"`}},
		{name: "local timezone rejected", env: map[string]string{"USER_TIMEZONE": "Local"}, wantErr: []string{"USER_TIMEZONE"}},
		{name: "missing database", env: map[string]string{"DATABASE_URL": ""}, wantErr: []string{"DATABASE_URL is required"}},
		{name: "budget with currency sign", env: map[string]string{"AI_BUDGET_USD": "20$"}, wantErr: []string{"AI_BUDGET_USD", `"20$"`}},
		{name: "budget with comma", env: map[string]string{"AI_BUDGET_USD": "20,5"}, wantErr: []string{"AI_BUDGET_USD"}},
		{name: "budget zero", env: map[string]string{"AI_BUDGET_USD": "0"}, wantErr: []string{"AI_BUDGET_USD"}},
		{name: "interval without unit", env: map[string]string{"SYNC_INTERVAL": "30"}, wantErr: []string{"SYNC_INTERVAL"}},
		{name: "interval negative", env: map[string]string{"SYNC_INTERVAL": "-5m"}, wantErr: []string{"SYNC_INTERVAL"}},
		{name: "read budget with space", env: map[string]string{"HIRIFY_DAILY_READ_BUDGET": "1 000"}, wantErr: []string{"HIRIFY_DAILY_READ_BUDGET"}},
		{name: "read budget above hirify limit", env: map[string]string{"HIRIFY_DAILY_READ_BUDGET": "5000"}, wantErr: []string{"1..1000"}},
		{name: "threshold out of range", env: map[string]string{"MATCH_THRESHOLD": "600"}, wantErr: []string{"MATCH_THRESHOLD"}},
		{name: "bad bool", env: map[string]string{"INIT_SYNC_ON_START": "yes"}, wantErr: []string{"INIT_SYNC_ON_START"}},
		{name: "bad log level", env: map[string]string{"LOG_LEVEL": "verbose"}, wantErr: []string{"LOG_LEVEL"}},
		{
			name:    "all errors reported together",
			env:     map[string]string{"AI_BUDGET_USD": "x", "MATCH_THRESHOLD": "0", "TELEGRAM_CHAT_ID": "abc"},
			wantErr: []string{"AI_BUDGET_USD", "MATCH_THRESHOLD", "TELEGRAM_CHAT_ID"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, k := range allVars {
				t.Setenv(k, "")
			}
			t.Setenv("DATABASE_URL", "postgres://x")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			c, err := Load()
			if len(tt.wantErr) == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if tt.check != nil {
					tt.check(t, c)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %v", tt.wantErr)
			}
			for _, w := range tt.wantErr {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not contain %q", err, w)
				}
			}
		})
	}
}
