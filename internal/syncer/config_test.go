package syncer

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"jobpilot/internal/hirify"
)

func TestParseSearchConfig(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    SearchConfig
		wantErr string
	}{
		{
			name: "defaults",
			in:   `{"filters":{"skills":"go"}}`,
			want: SearchConfig{Filters: map[string]string{"skills": "go"}, PeriodicPeriod: "day", InitPeriod: "month", InitLookbackDays: 14, PerPage: DefaultPerPage},
		},
		{
			name: "explicit",
			in:   `{"_comment":"x","feed_id":7,"filters":{},"periodic_period":"three_days","init_period":"week","init_lookback_days":5,"per_page":20}`,
			want: SearchConfig{FeedID: 7, Filters: map[string]string{}, PeriodicPeriod: "three_days", InitPeriod: "week", InitLookbackDays: 5, PerPage: 20},
		},
		{name: "bad periodic", in: `{"periodic_period":"year"}`, wantErr: "periodic_period"},
		{name: "bad init", in: `{"init_period":"hour"}`, wantErr: "init_period"},
		{name: "lookback too large", in: `{"init_lookback_days":45}`, wantErr: "init_lookback_days"},
		{name: "per_page too large", in: `{"per_page":500}`, wantErr: "per_page"},
		{name: "not json", in: `{`, wantErr: "parse"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseSearchConfig([]byte(tt.in))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.FeedID != tt.want.FeedID || got.PeriodicPeriod != tt.want.PeriodicPeriod || got.InitPeriod != tt.want.InitPeriod ||
				got.InitLookbackDays != tt.want.InitLookbackDays || got.PerPage != tt.want.PerPage || len(got.Filters) != len(tt.want.Filters) {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestRepoSearchConfigLoads(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	path := filepath.Join(filepath.Dir(file), "..", "..", "config", "search.json")
	if _, err := os.Stat(path); err != nil {
		t.Skip("config/search.json not present")
	}
	c, err := LoadSearchConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	// The file is personal (built from each user's own feed): check only that it is usable.
	if len(c.Filters) == 0 || c.InitLookbackDays <= 0 {
		t.Fatalf("unexpected config %+v", c)
	}
}

func TestFiltersFor(t *testing.T) {
	c := SearchConfig{Filters: map[string]string{"skills": "go", "period": "week"}}
	tests := []struct {
		name   string
		cfg    SearchConfig
		period string
		want   map[string]string
	}{
		{"period overrides, sort added", c, "day", map[string]string{"skills": "go", "period": "day", "sort_by": "newest"}},
		{"empty period keeps configured", c, "", map[string]string{"skills": "go", "period": "week", "sort_by": "newest"}},
		{"configured sort kept", SearchConfig{Filters: map[string]string{"sort_by": "oldest"}}, "month", map[string]string{"sort_by": "oldest", "period": "month"}},
		{"nil filters", SearchConfig{}, "day", map[string]string{"period": "day", "sort_by": "newest"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.cfg.FiltersFor(tt.period)
			if hirify.EncodeFilters(got) != hirify.EncodeFilters(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
	if c.Filters["period"] != "week" || c.Filters["sort_by"] != "" {
		t.Fatalf("config filters mutated: %v", c.Filters)
	}
}

func TestCutoff(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if got := (SearchConfig{InitLookbackDays: 14}).Cutoff(now); got == nil || !got.Equal(now.AddDate(0, 0, -14)) {
		t.Fatalf("cutoff = %v", got)
	}
	if got := (SearchConfig{}).Cutoff(now); got != nil {
		t.Fatalf("zero lookback cutoff = %v, want nil", got)
	}
}

func TestDetailStatus(t *testing.T) {
	cut := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		created time.Time
		cutoff  *time.Time
		dup     bool
		want    string
	}{
		{"fresh", cut.Add(time.Hour), &cut, false, StatusDetailed},
		{"exactly cutoff is fresh", cut, &cut, false, StatusDetailed},
		{"old", cut.Add(-time.Hour), &cut, false, StatusTooOld},
		{"old wins over dup", cut.Add(-time.Hour), &cut, true, StatusTooOld},
		{"no cutoff", cut.AddDate(-1, 0, 0), nil, false, StatusDetailed},
		{"unknown date", time.Time{}, &cut, false, StatusDetailed},
		{"duplicate", cut.Add(time.Hour), &cut, true, StatusDuplicate},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := detailStatus(tt.created, tt.cutoff, tt.dup); got != tt.want {
				t.Fatalf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestCardStatus(t *testing.T) {
	tests := []struct {
		card hirify.Card
		want string
	}{
		{hirify.Card{}, StatusPendingDetails},
		{hirify.Card{HasApplied: true}, StatusSkipped},
		{hirify.Card{InTracker: true}, StatusSkipped},
	}
	for _, tt := range tests {
		if got := cardStatus(tt.card); got != tt.want {
			t.Fatalf("%+v: got %s want %s", tt.card, got, tt.want)
		}
	}
}

func TestKeysAndHash(t *testing.T) {
	if got := IdempotencyKey(900003); got != "hirify:900003" {
		t.Fatalf("key = %s", got)
	}
	a := ContentHash("Senior Go", "desc")
	if a != ContentHash(" Senior Go ", "desc\n") {
		t.Fatal("hash should ignore surrounding whitespace")
	}
	if a == ContentHash("Senior Go", "desc2") || a == ContentHash("Senior Go\ndesc", "") {
		t.Fatal("hash collision on different content")
	}
	if len(a) != 64 {
		t.Fatalf("hash len %d", len(a))
	}
}

func TestCatchUpPeriod(t *testing.T) {
	h := time.Hour
	tests := []struct {
		base string
		gap  time.Duration
		want string
	}{
		{"day", 0, "day"},
		{"day", 30 * time.Minute, "day"},
		{"day", 22 * h, "day"},
		{"day", 23*h + 30*time.Minute, "three_days"}, // + 1h slack exceeds a day
		{"day", 50 * h, "three_days"},
		{"day", 4 * 24 * h, "week"},
		{"day", 10 * 24 * h, "month"},
		{"day", 90 * 24 * h, "month"},
		{"week", 2 * h, "week"}, // never narrower than the configured base
		{"week", 9 * 24 * h, "month"},
		{"month", 2 * h, "month"},
		{"bogus", 50 * h, "bogus"},
	}
	for _, tt := range tests {
		if got := CatchUpPeriod(tt.base, tt.gap); got != tt.want {
			t.Errorf("CatchUpPeriod(%q, %s) = %q, want %q", tt.base, tt.gap, got, tt.want)
		}
	}
}

func TestLoadSearchConfigMissingAndExample(t *testing.T) {
	_, err := LoadSearchConfig(filepath.Join(t.TempDir(), "search.json"))
	if err == nil || !strings.Contains(err.Error(), "make setup") || !strings.Contains(err.Error(), "search.example.json") {
		t.Fatalf("missing file error should point to make setup and the example, got %v", err)
	}
	c, err := LoadSearchConfig("../../config/search.example.json")
	if err != nil {
		t.Fatalf("example config: %v", err)
	}
	if c.FeedID != 0 || len(c.Filters) == 0 {
		t.Errorf("example config = %+v", c)
	}
}
