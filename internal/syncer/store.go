package syncer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"jobpilot/internal/events"
	"jobpilot/internal/hirify"
)

// Vacancy statuses written by the syncer (vacancies.status has no CHECK; see migration comment).
const (
	StatusPendingDetails = "pending_details" // card stored, full vacancy not read yet (backlog)
	StatusDetailed       = "detailed"        // full vacancy stored; announced via vacancies.synced
	StatusSkipped        = "skipped"         // card says has_applied or in_tracker: user already handles it
	StatusTooOld         = "too_old"         // init backfill: created_at older than the lookback cutoff
	StatusDuplicate      = "duplicate"       // re-post: same title+description as a vacancy already processed
	StatusUnavailable    = "unavailable"     // Hirify answered 404 on read
)

// KV keys.
const (
	// KVSyncRequested: set (any JSON value, optionally {"period":"week"}) to ask the syncer for a
	// manual run; the syncer polls it and deletes it when it starts the run.
	KVSyncRequested = "sync_requested"
	// KVLastRun: summary of the last finished run (Result as JSON).
	KVLastRun = "syncer.last_run"
)

// RequestManualSync asks the running syncer for a manual sync (picked up within ManualPoll).
// period may be "" for the configured periodic period.
func RequestManualSync(ctx context.Context, q events.Querier, period string) error {
	v := map[string]string{}
	if period != "" {
		if !validPeriods[period] {
			return fmt.Errorf("syncer: invalid period %q", period)
		}
		v["period"] = period
	}
	b, _ := json.Marshal(v)
	_, err := q.Exec(ctx, `INSERT INTO kv (key, value, updated_at) VALUES ($1, $2, now())
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`, KVSyncRequested, b)
	if err != nil {
		return fmt.Errorf("syncer: request manual sync: %w", err)
	}
	return nil
}

// takeManualRequest atomically consumes the manual-sync request, if any.
func takeManualRequest(ctx context.Context, q events.Querier) (requested bool, period string, err error) {
	var raw []byte
	err = q.QueryRow(ctx, `DELETE FROM kv WHERE key = $1 RETURNING value`, KVSyncRequested).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", fmt.Errorf("syncer: take manual request: %w", err)
	}
	var v struct {
		Period string `json:"period"`
	}
	_ = json.Unmarshal(raw, &v)
	if !validPeriods[v.Period] {
		v.Period = ""
	}
	return true, v.Period, nil
}

// IdempotencyKey is the vacancies.idempotency_key for a Hirify vacancy.
func IdempotencyKey(hirifyID int64) string { return "hirify:" + strconv.FormatInt(hirifyID, 10) }

// ContentHash is sha256(title + "\n" + description), hex. Used to detect edits and re-posts.
func ContentHash(title, description string) string {
	h := sha256.Sum256([]byte(strings.TrimSpace(title) + "\n" + strings.TrimSpace(description)))
	return hex.EncodeToString(h[:])
}

// cardStatus is the initial status for a newly seen card.
func cardStatus(c hirify.Card) string {
	if c.HasApplied || c.InTracker {
		return StatusSkipped
	}
	return StatusPendingDetails
}

// detailStatus decides the status of a pending vacancy after its full read.
// cutoff (may be nil) applies to init backfills; duplicate means the same content was already processed.
func detailStatus(createdAt time.Time, cutoff *time.Time, duplicate bool) string {
	switch {
	case cutoff != nil && !createdAt.IsZero() && createdAt.Before(*cutoff):
		return StatusTooOld
	case duplicate:
		return StatusDuplicate
	default:
		return StatusDetailed
	}
}

type upserted struct {
	ID       int64
	HirifyID int64
	Inserted bool
	Status   string
}

// upsertCard inserts a new card or, for a known vacancy, refreshes only card + last_synced_at.
func upsertCard(ctx context.Context, q events.Querier, runID int64, c hirify.Card) (upserted, error) {
	raw := c.Raw
	if len(raw) == 0 {
		var err error
		if raw, err = json.Marshal(c); err != nil {
			return upserted{}, fmt.Errorf("syncer: marshal card %d: %w", c.VacancyID, err)
		}
	}
	u := upserted{HirifyID: c.VacancyID}
	err := q.QueryRow(ctx, `
		INSERT INTO vacancies (idempotency_key, hirify_id, slug, title, card, can_apply_directly, status, first_sync_run_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (idempotency_key) DO UPDATE SET card = EXCLUDED.card, last_synced_at = now()
		RETURNING id, (xmax = 0), status`,
		IdempotencyKey(c.VacancyID), c.VacancyID, c.Slug, c.Title, raw, c.CanApplyDirectly, cardStatus(c), runID,
	).Scan(&u.ID, &u.Inserted, &u.Status)
	if err != nil {
		return upserted{}, fmt.Errorf("syncer: upsert vacancy %d: %w", c.VacancyID, err)
	}
	return u, nil
}

// pendingItem is a vacancy waiting for its full read. Cutoff is the cutoff of the init run that
// first stored it (nil when it was first seen by a periodic/manual run).
type pendingItem struct {
	ID       int64
	HirifyID int64
	Cutoff   *time.Time
}

const pendingSelect = `
	SELECT v.id, v.hirify_id, r.cutoff_at
	FROM vacancies v
	LEFT JOIN sync_runs r ON r.id = v.first_sync_run_id AND r.kind = 'init'
	WHERE v.status = 'pending_details' AND NOT (v.id = ANY($1))`

// pendingByHirifyIDs returns the pending vacancies among hirifyIDs, in the given order.
func pendingByHirifyIDs(ctx context.Context, q events.Querier, hirifyIDs []int64, exclude []int64) ([]pendingItem, error) {
	rows, err := q.Query(ctx, pendingSelect+` AND v.hirify_id = ANY($2)`, nz(exclude), hirifyIDs)
	if err != nil {
		return nil, fmt.Errorf("syncer: select page pending: %w", err)
	}
	items, err := scanPending(rows)
	if err != nil {
		return nil, err
	}
	pos := make(map[int64]int, len(hirifyIDs))
	for i, h := range hirifyIDs {
		pos[h] = i
	}
	ordered := make([]pendingItem, len(hirifyIDs))
	present := make([]bool, len(hirifyIDs))
	for _, it := range items {
		ordered[pos[it.HirifyID]] = it
		present[pos[it.HirifyID]] = true
	}
	out := items[:0]
	for i := range ordered {
		if present[i] {
			out = append(out, ordered[i])
		}
	}
	return out, nil
}

// oldestPending returns up to limit backlog vacancies, oldest first_synced_at first.
func oldestPending(ctx context.Context, q events.Querier, limit int, exclude []int64) ([]pendingItem, error) {
	rows, err := q.Query(ctx, pendingSelect+` ORDER BY v.first_synced_at, v.id LIMIT $2`, nz(exclude), limit)
	if err != nil {
		return nil, fmt.Errorf("syncer: select backlog: %w", err)
	}
	return scanPending(rows)
}

func scanPending(rows pgx.Rows) ([]pendingItem, error) {
	defer rows.Close()
	var out []pendingItem
	for rows.Next() {
		var it pendingItem
		if err := rows.Scan(&it.ID, &it.HirifyID, &it.Cutoff); err != nil {
			return nil, fmt.Errorf("syncer: scan pending: %w", err)
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("syncer: scan pending: %w", err)
	}
	return out, nil
}

func nz(ids []int64) []int64 {
	if ids == nil {
		return []int64{}
	}
	return ids
}

// applyDetails stores a full read. A pending vacancy moves to detailed/too_old/duplicate;
// a vacancy already past pending only gets its details refreshed (no status change, no event),
// so an edited vacancy is never announced twice. Returns the new status and whether the
// vacancy should be announced.
func applyDetails(ctx context.Context, tx pgx.Tx, it pendingItem, v hirify.Vacancy) (string, bool, error) {
	var cur string
	var oldHash *string
	err := tx.QueryRow(ctx, `SELECT status, content_hash FROM vacancies WHERE id = $1 FOR UPDATE`, it.ID).Scan(&cur, &oldHash)
	if err != nil {
		return "", false, fmt.Errorf("syncer: lock vacancy %d: %w", it.ID, err)
	}
	hash := ContentHash(v.Title, v.Description)

	status := cur
	if cur == StatusPendingDetails {
		var dup bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM vacancies WHERE content_hash = $1 AND id <> $2
			AND status NOT IN ('pending_details', 'too_old', 'unavailable'))`, hash, it.ID).Scan(&dup); err != nil {
			return "", false, fmt.Errorf("syncer: duplicate check %d: %w", it.ID, err)
		}
		status = detailStatus(v.CreatedAt, it.Cutoff, dup)
	}

	raw := v.Raw
	if len(raw) == 0 {
		if raw, err = json.Marshal(v); err != nil {
			return "", false, fmt.Errorf("syncer: marshal vacancy %d: %w", it.HirifyID, err)
		}
	}
	title := v.Title
	if title == "" {
		title = "(untitled)"
	}
	_, err = tx.Exec(ctx, `
		UPDATE vacancies SET
			title = $2, company = $3, url = $4, details = $5, description = $6,
			can_apply_directly = $7, published_at = $8, hirify_updated_at = $9,
			details_synced_at = now(), last_synced_at = now(), content_hash = $10, status = $11
		WHERE id = $1`,
		it.ID, title, nullStr(v.Company), nullStr(v.URL), raw, nullStr(v.Description),
		v.CanApplyDirectly, nullTime(v.CreatedAt), nullTime(v.UpdatedAt), hash, status)
	if err != nil {
		return "", false, fmt.Errorf("syncer: store details %d: %w", it.ID, err)
	}
	return status, cur == StatusPendingDetails && status == StatusDetailed, nil
}

func markUnavailable(ctx context.Context, q events.Querier, id int64) error {
	_, err := q.Exec(ctx, `UPDATE vacancies SET status = 'unavailable', last_synced_at = now()
		WHERE id = $1 AND status = 'pending_details'`, id)
	if err != nil {
		return fmt.Errorf("syncer: mark unavailable %d: %w", id, err)
	}
	return nil
}

// pageAllOlder reports whether every vacancy among hirifyIDs with a known published_at is older
// than cutoff, and at least one is known. Used to stop the init backfill.
func pageAllOlder(ctx context.Context, q events.Querier, hirifyIDs []int64, cutoff time.Time) (bool, error) {
	var known, newer int
	err := q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE published_at IS NOT NULL),
		count(*) FILTER (WHERE published_at >= $2) FROM vacancies WHERE hirify_id = ANY($1)`,
		hirifyIDs, cutoff).Scan(&known, &newer)
	if err != nil {
		return false, fmt.Errorf("syncer: cutoff check: %w", err)
	}
	return known > 0 && newer == 0, nil
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
