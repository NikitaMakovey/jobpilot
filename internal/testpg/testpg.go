// Package testpg gives integration tests a fresh, migrated Postgres schema.
//
// Set TEST_DATABASE_URL (e.g. postgres://postgres:test@127.0.0.1:5432/jobpilot?sslmode=disable);
// tests calling New/NewURL are skipped when it is unset. Each call creates a schema
// t_<random>, migrates it, points search_path at it, and drops it on cleanup.
package testpg

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jobpilot/internal/db"
)

// EnvVar is the variable holding the base database URL.
const EnvVar = "TEST_DATABASE_URL"

// NewURL creates a fresh migrated schema and returns a database URL whose search_path
// points at it (usable with db.Open or config.DatabaseURL). Skips the test if EnvVar is unset.
func NewURL(t testing.TB) string {
	t.Helper()
	base := os.Getenv(EnvVar)
	if base == "" {
		t.Skipf("%s not set; skipping Postgres integration test", EnvVar)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "t_" + hex.EncodeToString(b)

	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("testpg: connect: %v", err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatalf("testpg: create schema: %v", err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := pgx.Connect(cctx, base)
		if err != nil {
			t.Logf("testpg: cleanup connect: %v", err)
			return
		}
		defer c.Close(cctx)
		if _, err := c.Exec(cctx, "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
			t.Logf("testpg: drop schema: %v", err)
		}
	})

	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("testpg: parse %s: %v", EnvVar, err)
	}
	qv := u.Query()
	qv.Set("search_path", schema)
	u.RawQuery = qv.Encode()
	dsn := u.String()

	pool, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("testpg: open: %v", err)
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("testpg: migrate: %v", err)
	}
	return dsn
}

// New returns a pool on a fresh migrated schema, closed on test cleanup.
// Skips the test if EnvVar is unset.
func New(t testing.TB) *pgxpool.Pool {
	t.Helper()
	dsn := NewURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("testpg: open: %v", err)
	}
	t.Cleanup(pool.Close) // registered after the schema drop => runs before it
	return pool
}
