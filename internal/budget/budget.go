// Package budget tracks metered spend: the Claude API ledger (ai_usage) and the
// Hirify daily read/reveal counters (hirify_usage).
package budget

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jobpilot/internal/aiusage"
	"jobpilot/internal/events"
)

// Hirify metered actions.
const (
	ActionRead   = "read"
	ActionReveal = "reveal"
)

// Ledger records Claude usage. It satisfies claude.Recorder (claude.Usage = aiusage.Usage).
type Ledger struct {
	Pool     *pgxpool.Pool
	LimitUSD float64 // informational; the claude client enforces the cap via Spent
}

// Record stores one call's usage and cost.
func (l *Ledger) Record(ctx context.Context, u aiusage.Usage) error {
	var vac *int64
	if u.VacancyID != 0 {
		vac = &u.VacancyID
	}
	_, err := l.Pool.Exec(ctx, `
		INSERT INTO ai_usage (service, purpose, vacancy_id, model, input_tokens, output_tokens,
		                      cache_read_tokens, cache_write_tokens, cost_usd)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		u.Service, u.Purpose, vac, u.Model, u.InputTokens, u.OutputTokens,
		u.CacheReadTokens, u.CacheWriteTokens, u.CostUSD)
	if err != nil {
		return fmt.Errorf("budget: record usage: %w", err)
	}
	return nil
}

// Spent is the total recorded Claude cost in USD.
func (l *Ledger) Spent(ctx context.Context) (float64, error) {
	return l.sum(ctx, `SELECT COALESCE(sum(cost_usd), 0)::float8 FROM ai_usage`)
}

// SpentToday is the Claude cost recorded since 00:00 UTC.
func (l *Ledger) SpentToday(ctx context.Context) (float64, error) {
	return l.sum(ctx, `SELECT COALESCE(sum(cost_usd), 0)::float8 FROM ai_usage
		WHERE created_at >= date_trunc('day', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'`)
}

// Remaining is LimitUSD - Spent (may be negative).
func (l *Ledger) Remaining(ctx context.Context) (float64, error) {
	s, err := l.Spent(ctx)
	return l.LimitUSD - s, err
}

func (l *Ledger) sum(ctx context.Context, sql string) (float64, error) {
	var v float64
	if err := l.Pool.QueryRow(ctx, sql).Scan(&v); err != nil {
		return 0, fmt.Errorf("budget: sum usage: %w", err)
	}
	return v, nil
}

const today = `(now() AT TIME ZONE 'UTC')::date`

// HirifyTake atomically increments today's (UTC) counter for action if it is below limit.
// Returns false (and changes nothing) when the limit is reached.
func HirifyTake(ctx context.Context, q events.Querier, action string, limit int) (bool, error) {
	if limit <= 0 {
		return false, nil
	}
	var used int
	err := q.QueryRow(ctx, `
		INSERT INTO hirify_usage (day, action, used) VALUES (`+today+`, $1, 1)
		ON CONFLICT (day, action) DO UPDATE SET used = hirify_usage.used + 1
		WHERE hirify_usage.used < $2
		RETURNING used`, action, limit).Scan(&used)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("budget: hirify take %s: %w", action, err)
	}
	return true, nil
}

// HirifyRefund gives back one unit taken today (e.g. the request failed before Hirify counted it).
func HirifyRefund(ctx context.Context, q events.Querier, action string) error {
	_, err := q.Exec(ctx, `UPDATE hirify_usage SET used = used - 1
		WHERE day = `+today+` AND action = $1 AND used > 0`, action)
	if err != nil {
		return fmt.Errorf("budget: hirify refund %s: %w", action, err)
	}
	return nil
}

// HirifyUsedToday returns today's (UTC) counter for action.
func HirifyUsedToday(ctx context.Context, q events.Querier, action string) (int, error) {
	var used int
	err := q.QueryRow(ctx, `SELECT COALESCE((SELECT used FROM hirify_usage WHERE day = `+today+` AND action = $1), 0)`, action).Scan(&used)
	if err != nil {
		return 0, fmt.Errorf("budget: hirify used %s: %w", action, err)
	}
	return used, nil
}
