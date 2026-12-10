package syncer

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"jobpilot/internal/hirify"
	"jobpilot/internal/testpg"
)

// An edited vacancy that is already past pending_details gets its details and content_hash
// refreshed, but keeps its status and is not announced again.
func TestApplyDetailsEditDoesNotReannounce(t *testing.T) {
	pool := testpg.New(t)
	ctx := context.Background()
	u, err := upsertCard(ctx, pool, 0, hirify.Card{VacancyID: 42, Slug: "42-go", Title: "Go"})
	if err == nil {
		t.Fatal("run id 0 must violate the sync_runs FK") // sanity: first_sync_run_id is a real FK
	}
	var runID int64
	if err := pool.QueryRow(ctx, `INSERT INTO sync_runs (kind, period) VALUES ('periodic','day') RETURNING id`).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if u, err = upsertCard(ctx, pool, runID, hirify.Card{VacancyID: 42, Slug: "42-go", Title: "Go"}); err != nil || !u.Inserted {
		t.Fatalf("upsert: %+v %v", u, err)
	}
	it := pendingItem{ID: u.ID, HirifyID: 42}
	v := hirify.Vacancy{VacancyID: 42, Title: "Go", Description: "v1", CreatedAt: time.Now()}

	apply := func(v hirify.Vacancy) (string, bool) {
		t.Helper()
		var st string
		var pub bool
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			var err error
			st, pub, err = applyDetails(ctx, tx, it, v)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return st, pub
	}
	if st, pub := apply(v); st != StatusDetailed || !pub {
		t.Fatalf("first apply: %s %v", st, pub)
	}
	// Downstream moved it on (e.g. the matcher scored it).
	if _, err := pool.Exec(ctx, `UPDATE vacancies SET status = 'approved' WHERE id = $1`, u.ID); err != nil {
		t.Fatal(err)
	}
	v.Description = "v2 edited"
	if st, pub := apply(v); st != "approved" || pub {
		t.Fatalf("edit apply: %s %v", st, pub)
	}
	var hash, desc string
	_ = pool.QueryRow(ctx, `SELECT content_hash, description FROM vacancies WHERE id = $1`, u.ID).Scan(&hash, &desc)
	if hash != ContentHash("Go", "v2 edited") || desc != "v2 edited" {
		t.Fatalf("not refreshed: %s %s", hash, desc)
	}

	// Re-upserting the card updates only card/last_synced_at.
	u2, err := upsertCard(ctx, pool, runID, hirify.Card{VacancyID: 42, Slug: "42-go", Title: "Changed", HasApplied: true})
	if err != nil || u2.Inserted || u2.ID != u.ID || u2.Status != "approved" {
		t.Fatalf("re-upsert: %+v %v", u2, err)
	}
}
