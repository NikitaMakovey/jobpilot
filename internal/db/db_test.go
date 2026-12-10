package db_test

import (
	"context"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"jobpilot/internal/db"
	"jobpilot/internal/testpg"
)

func TestMigrateIdempotentAndConcurrent(t *testing.T) {
	pool := testpg.New(t) // already migrated once
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for range 5 {
		wg.Go(func() { errs <- db.Migrate(ctx, pool) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("re-migrate: %v", err)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("schema_migrations rows = %d, want 1", n)
	}
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('deliveries') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		t.Fatalf("deliveries table missing (err=%v)", err)
	}
}

func TestMigrateFSOrderAndFailureRollsBack(t *testing.T) {
	pool := testpg.New(t)
	ctx := context.Background()
	fsys := fstest.MapFS{
		"0100_a.sql": {Data: []byte(`CREATE TABLE zz_a (id int);`)},
		"0101_b.sql": {Data: []byte(`INSERT INTO zz_a VALUES (1); CREATE TABLE zz_b (id int REFERENCES nope);`)},
		"README.md":  {Data: []byte("ignored")},
	}
	if err := db.MigrateFS(ctx, pool, fsys); err == nil {
		t.Fatal("expected failure on 0101_b.sql")
	}
	var a, b bool
	_ = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version='0100_a.sql'),
		EXISTS(SELECT 1 FROM schema_migrations WHERE version='0101_b.sql')`).Scan(&a, &b)
	if !a || b {
		t.Fatalf("applied a=%v b=%v, want a only", a, b)
	}
	var rows int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM zz_a`).Scan(&rows)
	if rows != 0 {
		t.Fatalf("failed migration was not rolled back: zz_a has %d rows", rows)
	}
	// Fix the broken file and re-run: only b is applied.
	fsys["0101_b.sql"] = &fstest.MapFile{Data: []byte(`INSERT INTO zz_a VALUES (1);`)}
	if err := db.MigrateFS(ctx, pool, fsys); err != nil {
		t.Fatal(err)
	}
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM zz_a`).Scan(&rows)
	if rows != 1 {
		t.Fatalf("zz_a rows = %d, want 1", rows)
	}
}

func TestMigrateFSEmpty(t *testing.T) {
	pool := testpg.New(t)
	if err := db.MigrateFS(context.Background(), pool, fstest.MapFS{}); err == nil {
		t.Fatal("expected error for empty migrations")
	}
}

func TestOpenBadURL(t *testing.T) {
	if _, err := db.Open(context.Background(), "::not a url::"); err == nil {
		t.Fatal("expected parse error")
	}
}
