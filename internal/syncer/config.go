// Package syncer pulls vacancies from Hirify into Postgres: an initial backfill, then
// periodic polls, detail reads within the daily read budget, and a vacancies.synced event
// per batch of fully read vacancies (published in the same transaction as the data).
package syncer

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"time"
)

// Hirify period filter values.
var validPeriods = map[string]bool{"day": true, "three_days": true, "week": true, "month": true}

// DefaultPerPage is the search page size when search.json does not set per_page.
const DefaultPerPage = 50

// SearchConfig is config/search.json (personal, gitignored; template: config/search.example.json).
// feed_id is informational (the saved Hirify feed the filters came from); 0/null = none.
type SearchConfig struct {
	FeedID           int64             `json:"feed_id"`
	Filters          map[string]string `json:"filters"`
	PeriodicPeriod   string            `json:"periodic_period"`
	InitPeriod       string            `json:"init_period"`
	InitLookbackDays int               `json:"init_lookback_days"`
	PerPage          int               `json:"per_page"` // optional, default DefaultPerPage
}

// LoadSearchConfig reads and validates a search config file, filling defaults.
func LoadSearchConfig(path string) (SearchConfig, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return SearchConfig{}, fmt.Errorf("syncer: search config %s not found (it is personal and not in git): "+
			"run 'make setup', or copy config/search.example.json to config/search.json and edit it "+
			"(SEARCH_CONFIG sets another path): %w", path, err)
	}
	if err != nil {
		return SearchConfig{}, fmt.Errorf("syncer: read search config: %w", err)
	}
	return ParseSearchConfig(b)
}

// ParseSearchConfig parses and validates search config JSON, filling defaults.
func ParseSearchConfig(b []byte) (SearchConfig, error) {
	var c SearchConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return SearchConfig{}, fmt.Errorf("syncer: parse search config: %w", err)
	}
	if c.PeriodicPeriod == "" {
		c.PeriodicPeriod = "day"
	}
	if c.InitPeriod == "" {
		c.InitPeriod = "month"
	}
	if c.InitLookbackDays == 0 {
		c.InitLookbackDays = 14
	}
	if c.PerPage == 0 {
		c.PerPage = DefaultPerPage
	}
	if err := c.Validate(); err != nil {
		return SearchConfig{}, err
	}
	return c, nil
}

// Validate checks periods, lookback and page size.
func (c SearchConfig) Validate() error {
	if !validPeriods[c.PeriodicPeriod] {
		return fmt.Errorf("syncer: invalid periodic_period %q (day|three_days|week|month)", c.PeriodicPeriod)
	}
	if !validPeriods[c.InitPeriod] {
		return fmt.Errorf("syncer: invalid init_period %q (day|three_days|week|month)", c.InitPeriod)
	}
	if c.InitLookbackDays < 0 || c.InitLookbackDays > 31 {
		return fmt.Errorf("syncer: init_lookback_days %d out of range 0..31", c.InitLookbackDays)
	}
	if c.PerPage < 1 || c.PerPage > 100 {
		return fmt.Errorf("syncer: per_page %d out of range 1..100", c.PerPage)
	}
	return nil
}

// FiltersFor returns the search filters for one run: the configured filters plus period and
// sort_by=newest (unless sort_by is configured). The config map is not modified.
func (c SearchConfig) FiltersFor(period string) map[string]string {
	f := make(map[string]string, len(c.Filters)+2)
	maps.Copy(f, c.Filters)
	if period != "" {
		f["period"] = period
	}
	if f["sort_by"] == "" {
		f["sort_by"] = "newest"
	}
	return f
}

// Cutoff is the init-sync lower bound on vacancy created_at: now - init_lookback_days.
// Zero lookback means no cutoff (nil).
func (c SearchConfig) Cutoff(now time.Time) *time.Time {
	if c.InitLookbackDays <= 0 {
		return nil
	}
	t := now.Add(-time.Duration(c.InitLookbackDays) * 24 * time.Hour)
	return &t
}
