package syncer_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jobpilot/internal/events"
	"jobpilot/internal/hirify"
	"jobpilot/internal/syncer"
	"jobpilot/internal/testpg"
)

// fakeVac is one vacancy in the fake Hirify catalogue.
type fakeVac struct {
	ID         int64
	Title      string
	Desc       string
	Created    time.Time
	HasApplied bool
	InTracker  bool
}

// fakeHirify serves /api/agent/vacancies (newest first, paged) and /api/agent/vacancies/{id}.
type fakeHirify struct {
	mu        sync.Mutex
	vacs      []fakeVac
	readLimit int            // server daily opens; 0 = 1000
	hideQuota bool           // omit meta.quota so only a 429 reveals exhaustion
	opened    map[int64]bool // ids charged today
	searches  []string       // raw queries
	reads     []int64
}

func newFake(vacs []fakeVac) *fakeHirify {
	slices.SortFunc(vacs, func(a, b fakeVac) int { return b.Created.Compare(a.Created) })
	return &fakeHirify{vacs: vacs, opened: map[int64]bool{}}
}

func (f *fakeHirify) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != "Bearer test-key" {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"unauthorized","message":"bad key"}}`))
		return
	}
	const prefix = "/api/agent/vacancies"
	switch {
	case r.URL.Path == prefix:
		f.searches = append(f.searches, r.URL.RawQuery)
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		if page < 1 {
			page = 1
		}
		if per < 1 {
			per = 20
		}
		lo, hi := min((page-1)*per, len(f.vacs)), min(page*per, len(f.vacs))
		cards := make([]map[string]any, 0, hi-lo)
		for _, v := range f.vacs[lo:hi] {
			cards = append(cards, map[string]any{
				"vacancy_id": v.ID, "title": v.Title, "slug": fmt.Sprintf("%d-slug", v.ID),
				"skills": []string{"go"}, "has_applied": v.HasApplied, "in_tracker": v.InTracker,
			})
		}
		last := (len(f.vacs) + per - 1) / per
		writeJSON(w, map[string]any{"ok": true, "data": cards,
			"meta": map[string]any{"page": page, "per_page": per, "total": len(f.vacs), "last_page": last, "mode": "compact"}})
	case strings.HasPrefix(r.URL.Path, prefix+"/"):
		id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, prefix+"/"), 10, 64)
		i := slices.IndexFunc(f.vacs, func(v fakeVac) bool { return v.ID == id })
		if i < 0 {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"not_found","message":"Vacancy not found"}}`))
			return
		}
		limit := f.readLimit
		if limit == 0 {
			limit = 1000
		}
		charged := !f.opened[id]
		if charged && len(f.opened) >= limit {
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"quota_exceeded","message":"Daily allowance of vacancy opens is exhausted"}}`))
			return
		}
		f.opened[id] = true
		f.reads = append(f.reads, id)
		v := f.vacs[i]
		meta := map[string]any{"charged": charged, "quota": map[string]any{
			"action": "vacancy_opens", "limit": limit, "used": len(f.opened), "remaining": limit - len(f.opened)}}
		if f.hideQuota {
			meta = map[string]any{"charged": charged}
		}
		writeJSON(w, map[string]any{"ok": true,
			"data": map[string]any{
				"vacancy_id": v.ID, "id": v.ID, "title": v.Title, "slug": fmt.Sprintf("%d-slug", v.ID),
				"url": fmt.Sprintf("https://hirify.me/jobs/%d", v.ID), "company": "Acme", "description": v.Desc,
				"can_apply_directly": true, "created_at": v.Created.UTC().Format(time.RFC3339Nano),
				"updated_at": v.Created.UTC().Format(time.RFC3339Nano),
			},
			"meta": meta,
		})
	default:
		w.WriteHeader(404)
	}
}

func writeJSON(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }

func (f *fakeHirify) counts() (searches, reads int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.searches), len(f.reads)
}

// recent builds n vacancies created within the last hours, ids from start.
func recent(start int64, n int) []fakeVac {
	out := make([]fakeVac, n)
	for i := range out {
		id := start + int64(i)
		out[i] = fakeVac{ID: id, Title: fmt.Sprintf("Senior Go #%d", id), Desc: fmt.Sprintf("desc %d", id),
			Created: time.Now().Add(-time.Duration(i+1) * time.Hour)}
	}
	return out
}

func setup(t *testing.T, vacs []fakeVac) (*pgxpool.Pool, *fakeHirify, *syncer.Syncer) {
	t.Helper()
	pool := testpg.New(t)
	fake := newFake(vacs)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	logger := slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelWarn}))
	client := hirify.New(srv.URL, "test-key", hirify.WithRateLimits(1000, 1000), hirify.WithRetry(1, time.Millisecond), hirify.WithLogger(logger))
	s := &syncer.Syncer{
		Pool:   pool,
		Hirify: client,
		Search: syncer.SearchConfig{Filters: map[string]string{"skills": "go"}, PeriodicPeriod: "day", InitPeriod: "month",
			InitLookbackDays: 14, PerPage: 5},
		DailyReadBudget: 800,
		InitOnStart:     true,
		Logger:          logger,
	}
	return pool, fake, s
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

func statusCounts(t *testing.T, pool *pgxpool.Pool) map[string]int {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT status, count(*) FROM vacancies GROUP BY status`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var s string
		var n int
		if err := rows.Scan(&s, &n); err != nil {
			t.Fatal(err)
		}
		out[s] = n
	}
	return out
}

// announced returns the vacancy ids of all vacancies.synced events (and the event count).
func announced(t *testing.T, pool *pgxpool.Pool) ([]int64, int) {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT payload FROM events WHERE topic = $1 ORDER BY id`, events.TopicVacanciesSynced)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []int64
	n := 0
	for rows.Next() {
		var p events.VacanciesSynced
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, p.VacancyIDs...)
		n++
	}
	return ids, n
}

func mustRun(t *testing.T, s *syncer.Syncer, kind syncer.Kind) syncer.Result {
	t.Helper()
	res, err := s.RunOnce(context.Background(), kind, "")
	if err != nil {
		t.Fatalf("RunOnce(%s): %v", kind, err)
	}
	return res
}

func TestPeriodicCatchUpAfterDowntime(t *testing.T) {
	tests := []struct {
		name       string
		lastStatus string // "" = no earlier run
		lastAgo    time.Duration
		want       string
	}{
		{"first run uses the base period", "", 0, "period=day"},
		{"recent success", "done", 20 * time.Minute, "period=day"},
		{"two days down", "done", 50 * time.Hour, "period=three_days"},
		{"partial counts as success", "partial", 5 * 24 * time.Hour, "period=week"},
		{"failed runs do not count", "failed", 10 * time.Minute, "period=day"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool, fake, s := setup(t, recent(3000, 2))
			ctx := context.Background()
			if tc.lastStatus != "" {
				if _, err := pool.Exec(ctx, `INSERT INTO sync_runs (kind, period, status, started_at, finished_at)
					VALUES ('periodic', 'day', $1, now() - make_interval(secs => $2), now())`, tc.lastStatus, tc.lastAgo.Seconds()); err != nil {
					t.Fatal(err)
				}
			}
			if tc.lastStatus == "failed" {
				// An older success two days ago: the failed run in between must not hide the gap.
				if _, err := pool.Exec(ctx, `INSERT INTO sync_runs (kind, period, status, started_at, finished_at)
					VALUES ('periodic', 'day', 'done', now() - interval '50 hours', now() - interval '50 hours')`); err != nil {
					t.Fatal(err)
				}
				tc.want = "period=three_days"
			}
			res := mustRun(t, s, syncer.KindPeriodic)
			if !strings.Contains(fake.searches[0], tc.want) || "period="+res.Period != tc.want {
				t.Fatalf("query %q period %q, want %s", fake.searches[0], res.Period, tc.want)
			}
			// The next run right after is back to the base period.
			_ = mustRun(t, s, syncer.KindPeriodic)
			if last := fake.searches[len(fake.searches)-1]; !strings.Contains(last, "period=day") {
				t.Fatalf("follow-up query %q", last)
			}
		})
	}
}

func TestIdempotentRuns(t *testing.T) {
	pool, fake, s := setup(t, recent(1000, 12))
	ctx := context.Background()

	res := mustRun(t, s, syncer.KindInit)
	if res.Status != syncer.RunDone || res.NewVacancies != 12 || res.Detailed != 12 || res.ReadsUsed != 12 || res.Pages != 3 || res.Events != 3 {
		t.Fatalf("first init: %+v", res)
	}
	if !strings.Contains(fake.searches[0], "period=month") || !strings.Contains(fake.searches[0], "sort_by=newest") {
		t.Fatalf("init search query %q", fake.searches[0])
	}
	ids, n := announced(t, pool)
	if n != 3 || len(ids) != 12 {
		t.Fatalf("events=%d ids=%d", n, len(ids))
	}
	if done, err := s.InitDone(ctx); err != nil || !done {
		t.Fatalf("InitDone = %v, %v", done, err)
	}

	// Run again (init and periodic): no duplicates, no new events, no new reads.
	_, readsBefore := fake.counts()
	res2 := mustRun(t, s, syncer.KindInit)
	if res2.NewVacancies != 0 || res2.Detailed != 0 || res2.Events != 0 || res2.Status != syncer.RunDone {
		t.Fatalf("second init: %+v", res2)
	}
	res3 := mustRun(t, s, syncer.KindPeriodic)
	if res3.NewVacancies != 0 || res3.Events != 0 || res3.Pages != 1 {
		t.Fatalf("periodic: %+v (should stop after the first all-known page)", res3)
	}
	if !strings.Contains(fake.searches[len(fake.searches)-1], "period=day") {
		t.Fatalf("periodic query %q", fake.searches[len(fake.searches)-1])
	}
	if _, reads := fake.counts(); reads != readsBefore {
		t.Fatalf("re-runs read again: %d -> %d", readsBefore, reads)
	}
	var total int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM vacancies`).Scan(&total)
	if total != 12 {
		t.Fatalf("vacancies = %d, want 12", total)
	}
	if _, n2 := announced(t, pool); n2 != 3 {
		t.Fatalf("events after re-runs = %d, want 3", n2)
	}
	var deliveries int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM deliveries WHERE consumer = $1`, events.ConsumerMatcher).Scan(&deliveries)
	if deliveries != 3 {
		t.Fatalf("matcher deliveries = %d", deliveries)
	}

	// A vacancy row has the stored details.
	var key, company, url, desc, hash string
	var published *time.Time
	var direct bool
	err := pool.QueryRow(ctx, `SELECT idempotency_key, company, url, description, content_hash, published_at, can_apply_directly
		FROM vacancies WHERE hirify_id = 1000`).Scan(&key, &company, &url, &desc, &hash, &published, &direct)
	if err != nil {
		t.Fatal(err)
	}
	if key != "hirify:1000" || company != "Acme" || !strings.Contains(url, "1000") || desc != "desc 1000" ||
		hash != syncer.ContentHash("Senior Go #1000", "desc 1000") || published == nil || !direct {
		t.Fatalf("row: %s %s %s %s %s %v %v", key, company, url, desc, hash, published, direct)
	}

	// New vacancy appears: periodic picks up only it.
	fake.mu.Lock()
	fake.vacs = append([]fakeVac{{ID: 2000, Title: "Go AI", Desc: "new", Created: time.Now()}}, fake.vacs...)
	fake.mu.Unlock()
	res4 := mustRun(t, s, syncer.KindPeriodic)
	if res4.NewVacancies != 1 || res4.Detailed != 1 || res4.Events != 1 {
		t.Fatalf("periodic with a new vacancy: %+v", res4)
	}
}

func TestInitCutoffStopsPaging(t *testing.T) {
	vacs := recent(1, 8) // ids 1..8 fresh
	for i := range 12 {  // ids 101..112 older than the 14-day lookback
		id := int64(101 + i)
		vacs = append(vacs, fakeVac{ID: id, Title: fmt.Sprintf("Old %d", id), Desc: "old",
			Created: time.Now().AddDate(0, 0, -15-i)})
	}
	pool, fake, s := setup(t, vacs)

	res := mustRun(t, s, syncer.KindInit)
	// page1: 5 fresh; page2: 3 fresh + 2 old (continue); page3: 5 old -> stop. Page 4 never fetched.
	if res.Status != syncer.RunDone || res.Pages != 3 || res.Detailed != 8 || res.TooOld != 7 || res.ReadsUsed != 15 {
		t.Fatalf("init: %+v", res)
	}
	if searches, _ := fake.counts(); searches != 3 {
		t.Fatalf("searches = %d, want 3", searches)
	}
	st := statusCounts(t, pool)
	if st[syncer.StatusDetailed] != 8 || st[syncer.StatusTooOld] != 7 || len(st) != 2 {
		t.Fatalf("statuses = %v", st)
	}
	ids, _ := announced(t, pool)
	if len(ids) != 8 {
		t.Fatalf("announced %d, want 8 (too_old must not be announced)", len(ids))
	}
	var cutoff *time.Time
	_ = pool.QueryRow(context.Background(), `SELECT cutoff_at FROM sync_runs WHERE id = $1`, res.RunID).Scan(&cutoff)
	if cutoff == nil || time.Since(*cutoff) < 14*24*time.Hour-time.Minute {
		t.Fatalf("cutoff_at = %v", cutoff)
	}
}

func TestLocalBudgetExhaustionLeavesBacklog(t *testing.T) {
	pool, fake, s := setup(t, recent(1, 10))
	s.DailyReadBudget = 4

	res := mustRun(t, s, syncer.KindPeriodic)
	if res.Status != syncer.RunPartial || !res.Exhausted || res.Detailed != 4 || res.NewVacancies != 10 || res.Pages != 2 {
		t.Fatalf("exhausted run: %+v", res)
	}
	if _, reads := fake.counts(); reads != 4 {
		t.Fatalf("server reads = %d, want 4", reads)
	}
	if st := statusCounts(t, pool); st[syncer.StatusPendingDetails] != 6 || st[syncer.StatusDetailed] != 4 {
		t.Fatalf("statuses = %v", st)
	}
	var runStatus string
	var readsUsed int
	_ = pool.QueryRow(context.Background(), `SELECT status, reads_used FROM sync_runs WHERE id = $1`, res.RunID).Scan(&runStatus, &readsUsed)
	if runStatus != "partial" || readsUsed != 4 {
		t.Fatalf("sync_runs: %s %d", runStatus, readsUsed)
	}

	// Next day (more budget): the next periodic run sees no new cards but drains the backlog.
	s.DailyReadBudget = 800
	res2 := mustRun(t, s, syncer.KindPeriodic)
	if res2.Status != syncer.RunDone || res2.NewVacancies != 0 || res2.Detailed != 6 || res2.Pages != 1 {
		t.Fatalf("drain run: %+v", res2)
	}
	ids, _ := announced(t, pool)
	slices.Sort(ids)
	if len(slices.Compact(ids)) != 10 {
		t.Fatalf("announced %d unique ids, want 10", len(ids))
	}
}

func TestServerQuotaExhaustionInit(t *testing.T) {
	pool, fake, s := setup(t, recent(1, 10))
	fake.readLimit = 3
	fake.hideQuota = true // the 4th read gets a 429 "allowance exhausted"

	res := mustRun(t, s, syncer.KindInit)
	// Init stops paging once reads are impossible (cutoff cannot be checked).
	if res.Status != syncer.RunPartial || !res.Exhausted || res.Detailed != 3 || res.Pages != 1 {
		t.Fatalf("init: %+v", res)
	}
	var used int
	_ = pool.QueryRow(context.Background(), `SELECT COALESCE(sum(used),0) FROM hirify_usage WHERE action = 'read'`).Scan(&used)
	if used != 3 {
		t.Fatalf("local read counter = %d, want 3 (refused read refunded)", used)
	}
	if done, _ := s.InitDone(context.Background()); done {
		t.Fatal("init must not be done after a partial run")
	}

	// Quota resets: the next init run resumes and finishes.
	fake.mu.Lock()
	fake.readLimit, fake.opened = 0, map[int64]bool{}
	fake.mu.Unlock()
	res2 := mustRun(t, s, syncer.KindInit)
	if res2.Status != syncer.RunDone || res2.Detailed != 7 || res2.NewVacancies != 5 {
		t.Fatalf("resumed init: %+v", res2)
	}
	if st := statusCounts(t, pool); st[syncer.StatusDetailed] != 10 {
		t.Fatalf("statuses = %v", st)
	}
}

func TestSkipAppliedAndDuplicates(t *testing.T) {
	vacs := recent(1, 6)
	vacs[1].HasApplied = true
	vacs[2].InTracker = true
	vacs[4].Title, vacs[4].Desc = vacs[3].Title, vacs[3].Desc // re-post of #4 under a new id
	pool, fake, s := setup(t, vacs)

	res := mustRun(t, s, syncer.KindInit)
	if res.Skipped != 2 || res.Duplicates != 1 || res.Detailed != 3 || res.NewVacancies != 6 {
		t.Fatalf("init: %+v", res)
	}
	fake.mu.Lock()
	reads := slices.Clone(fake.reads)
	fake.mu.Unlock()
	if slices.Contains(reads, 2) || slices.Contains(reads, 3) {
		t.Fatalf("skipped vacancies were read: %v", reads)
	}
	st := statusCounts(t, pool)
	if st[syncer.StatusSkipped] != 2 || st[syncer.StatusDuplicate] != 1 || st[syncer.StatusDetailed] != 3 {
		t.Fatalf("statuses = %v", st)
	}
	ids, _ := announced(t, pool)
	if len(ids) != 3 {
		t.Fatalf("announced %v", ids)
	}
}

func TestNotFoundMarkedUnavailable(t *testing.T) {
	pool, fake, s := setup(t, recent(1, 3))
	// Card is listed but the read 404s: serve a search that includes a ghost id.
	fake.mu.Lock()
	fake.vacs = append(fake.vacs, fakeVac{ID: 999, Title: "ghost", Created: time.Now().Add(-48 * time.Hour)})
	fake.mu.Unlock()
	srvFake := &ghost{fakeHirify: fake, ghostID: 999}
	srv := httptest.NewServer(srvFake)
	t.Cleanup(srv.Close)
	s.Hirify = hirify.New(srv.URL, "test-key", hirify.WithRateLimits(1000, 1000), hirify.WithRetry(1, time.Millisecond))

	res := mustRun(t, s, syncer.KindPeriodic)
	if res.Status != syncer.RunDone || res.Unavailable != 1 || res.Detailed != 3 {
		t.Fatalf("run: %+v", res)
	}
	if st := statusCounts(t, pool); st[syncer.StatusUnavailable] != 1 {
		t.Fatalf("statuses = %v", st)
	}
	var used int
	_ = pool.QueryRow(context.Background(), `SELECT COALESCE(sum(used),0) FROM hirify_usage WHERE action = 'read'`).Scan(&used)
	if used != 3 {
		t.Fatalf("read counter = %d, want 3 (404 refunded)", used)
	}
}

// ghost answers 404 for reads of ghostID.
type ghost struct {
	*fakeHirify
	ghostID int64
}

func (g *ghost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == fmt.Sprintf("/api/agent/vacancies/%d", g.ghostID) {
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"not_found","message":"gone"}}`))
		return
	}
	g.fakeHirify.ServeHTTP(w, r)
}

func TestRunLoopInitThenManual(t *testing.T) {
	pool, _, s := setup(t, recent(1, 4))
	s.Interval = time.Hour
	s.ManualPoll = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	waitFor(t, func() bool {
		ok, _ := s.InitDone(context.Background())
		return ok
	})
	if err := syncer.RequestManualSync(context.Background(), pool, "week"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		var n int
		_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM sync_runs WHERE kind = 'manual' AND period = 'week' AND status = 'done'`).Scan(&n)
		return n == 1
	})
	var left int
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM kv WHERE key = $1`, syncer.KVSyncRequested).Scan(&left)
	if left != 0 {
		t.Fatal("sync_requested not consumed")
	}
	var last syncer.Result
	var raw []byte
	if err := pool.QueryRow(context.Background(), `SELECT value FROM kv WHERE key = $1`, syncer.KVLastRun).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(raw, &last)
	if last.Kind != syncer.KindManual {
		t.Fatalf("last run = %+v", last)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
	if err := syncer.RequestManualSync(context.Background(), pool, "year"); err == nil {
		t.Fatal("invalid period accepted")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}
