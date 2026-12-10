package matching_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jobpilot/internal/claude"
	"jobpilot/internal/events"
	"jobpilot/internal/matching"
	"jobpilot/internal/testpg"
)

// fakeLLM returns a canned result per vacancy id.
type fakeLLM struct {
	mu       sync.Mutex
	results  map[int64]matching.Result
	errs     map[int64]error
	calls    map[int64]int
	reqs     []claude.Request
	delay    time.Duration
	inflight atomic.Int32
	maxSeen  atomic.Int32
}

func newFake() *fakeLLM {
	return &fakeLLM{results: map[int64]matching.Result{}, errs: map[int64]error{}, calls: map[int64]int{}}
}

func (f *fakeLLM) Structured(ctx context.Context, r claude.Request, out any) (claude.Usage, error) {
	n := f.inflight.Add(1)
	defer f.inflight.Add(-1)
	for {
		m := f.maxSeen.Load()
		if n <= m || f.maxSeen.CompareAndSwap(m, n) {
			break
		}
	}
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return claude.Usage{}, ctx.Err()
		}
	}
	f.mu.Lock()
	f.calls[r.VacancyID]++
	f.reqs = append(f.reqs, r)
	res, ok := f.results[r.VacancyID]
	err := f.errs[r.VacancyID]
	f.mu.Unlock()
	if err != nil {
		return claude.Usage{}, err
	}
	if !ok {
		res = matching.Result{Score: 50, Verdict: "v", Summary: "s"}
	}
	b, _ := json.Marshal(res)
	return claude.Usage{CostUSD: 0.01}, json.Unmarshal(b, out)
}

func (f *fakeLLM) callCount(id int64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[id]
}

var hirifySeq atomic.Int64

func insertVacancy(t *testing.T, pool *pgxpool.Pool, status, title string) int64 {
	t.Helper()
	h := 1_000_000 + hirifySeq.Add(1)
	details := fmt.Sprintf(`{"vacancy_id": %d, "title": %q, "company": "Acme", "skills": ["go"], "grades": ["senior"],
		"description": "We build Go services.", "description_format": "text", "created_at": "2026-12-09T11:33:22.000000Z"}`, h, title)
	var id int64
	err := pool.QueryRow(context.Background(), `
		INSERT INTO vacancies (idempotency_key, hirify_id, slug, title, card, details, status)
		VALUES ($1, $2, $3, $4, '{}'::jsonb, $5::jsonb, $6) RETURNING id`,
		fmt.Sprintf("hirify:%d", h), h, fmt.Sprintf("%d-slug", h), title, details, status).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func status(t *testing.T, pool *pgxpool.Pool, id int64) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(context.Background(), `SELECT status FROM vacancies WHERE id=$1`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func countApprovedEvents(t *testing.T, pool *pgxpool.Pool, id int64) int {
	t.Helper()
	var n int
	err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM events e JOIN deliveries d ON d.event_id = e.id
		WHERE e.topic = $1 AND e.dedup_key = $2 AND d.consumer = $3`,
		events.TopicMatchApproved, fmt.Sprintf("match:%d", id), events.ConsumerSender).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func newMatcher(pool *pgxpool.Pool, f *fakeLLM) *matching.Matcher {
	return &matching.Matcher{
		Pool: pool, LLM: f, Model: "claude-test", Threshold: 60, Concurrency: 3,
		System: []claude.SystemBlock{{Text: "SYS", Cache: true}},
	}
}

func syncedEvent(t *testing.T, attempt int, ids ...int64) events.Event {
	b, err := json.Marshal(events.VacanciesSynced{SyncRunID: 1, VacancyIDs: ids})
	if err != nil {
		t.Fatal(err)
	}
	return events.Event{ID: 1, Topic: events.TopicVacanciesSynced, Payload: b, Attempt: attempt}
}

func TestHandleApprovedRejectedAndRedelivery(t *testing.T) {
	pool := testpg.New(t)
	ctx := context.Background()
	f := newFake()
	m := newMatcher(pool, f)

	good := insertVacancy(t, pool, "detailed", "Senior Go Engineer")
	edge := insertVacancy(t, pool, "detailed", "Go at threshold")
	weak := insertVacancy(t, pool, "detailed", "Java dev")
	blocked := insertVacancy(t, pool, "detailed", "Go, US citizens only")
	pending := insertVacancy(t, pool, "pending_details", "not yet read")

	f.results[good] = matching.Result{Score: 88, Verdict: "Сильный матч", Summary: "Go + AI.", Pros: []string{"Go"}, Nuances: []string{"таймзона"}}
	f.results[edge] = matching.Result{Score: 60, Verdict: "Пограничный", Summary: "ok"}
	f.results[weak] = matching.Result{Score: 35, Verdict: "Слабый", Summary: "Java", Cons: []string{"нет Java"}}
	f.results[blocked] = matching.Result{Score: 90, Verdict: "x", Summary: "y", Dealbreakers: []string{"только граждане США"}}

	ev := syncedEvent(t, 1, good, edge, weak, blocked, pending, good /* duplicate id */)
	if err := m.Handle(ctx, ev); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		id         int64
		wantStatus string
		wantEvents int
		wantMatch  bool
	}{
		{good, "approved", 1, true},
		{edge, "approved", 1, true},
		{weak, "rejected", 0, true},
		{blocked, "rejected", 0, true},
		{pending, "pending_details", 0, false},
	}
	for _, tt := range tests {
		if got := status(t, pool, tt.id); got != tt.wantStatus {
			t.Errorf("vacancy %d status = %s, want %s", tt.id, got, tt.wantStatus)
		}
		if got := countApprovedEvents(t, pool, tt.id); got != tt.wantEvents {
			t.Errorf("vacancy %d events = %d, want %d", tt.id, got, tt.wantEvents)
		}
		var n int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM matches WHERE vacancy_id=$1`, tt.id).Scan(&n)
		if (n == 1) != tt.wantMatch {
			t.Errorf("vacancy %d matches rows = %d", tt.id, n)
		}
	}
	if f.callCount(pending) != 0 {
		t.Error("pending_details vacancy was scored")
	}
	if f.callCount(good) != 1 {
		t.Errorf("duplicate id scored %d times", f.callCount(good))
	}

	// Stored match content and event payload.
	var (
		score                  int
		approved               bool
		verdict, model         string
		pros, nuances, dbreaks []string
	)
	err := pool.QueryRow(ctx, `SELECT score, approved, verdict, model, pros, nuances, dealbreakers FROM matches WHERE vacancy_id=$1`, good).
		Scan(&score, &approved, &verdict, &model, &pros, &nuances, &dbreaks)
	if err != nil {
		t.Fatal(err)
	}
	if score != 88 || !approved || verdict != "Сильный матч" || model != "claude-test" ||
		len(pros) != 1 || len(nuances) != 1 || dbreaks == nil || len(dbreaks) != 0 {
		t.Errorf("bad match row: %d %v %q %q %v %v %v", score, approved, verdict, model, pros, nuances, dbreaks)
	}
	var payload events.MatchApproved
	var raw []byte
	if err := pool.QueryRow(ctx, `SELECT payload FROM events WHERE dedup_key=$1`, fmt.Sprintf("match:%d", good)).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(raw, &payload)
	if payload.VacancyID != good || payload.Score != 88 || payload.MatchID == 0 {
		t.Errorf("bad payload %+v", payload)
	}

	// Request shape.
	f.mu.Lock()
	req := f.reqs[0]
	f.mu.Unlock()
	if req.Purpose != "match" || req.Model != "claude-test" || req.ToolName != matching.ToolName ||
		len(req.System) != 1 || !req.System[0].Cache || !strings.Contains(req.User, "<vacancy>") ||
		!strings.Contains(req.User, "We build Go services.") || req.VacancyID == 0 {
		t.Errorf("bad request: %+v", req)
	}

	// Redelivery: nothing is re-scored or re-published.
	if err := m.Handle(ctx, syncedEvent(t, 2, good, edge, weak, blocked)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{good, edge, weak, blocked} {
		if c := f.callCount(id); c != 1 {
			t.Errorf("vacancy %d scored %d times after redelivery", id, c)
		}
	}
	if got := countApprovedEvents(t, pool, good); got != 1 {
		t.Errorf("events after redelivery = %d", got)
	}
}

func TestHandleBudgetExceeded(t *testing.T) {
	pool := testpg.New(t)
	f := newFake()
	m := newMatcher(pool, f)
	id := insertVacancy(t, pool, "detailed", "Go")
	f.errs[id] = fmt.Errorf("%w: spent $90", claude.ErrBudgetExceeded)

	err := m.Handle(context.Background(), syncedEvent(t, 1, id))
	if !errors.Is(err, claude.ErrBudgetExceeded) {
		t.Fatalf("err = %v, want ErrBudgetExceeded", err)
	}
	if events.IsPermanent(err) {
		t.Error("budget error must be retryable")
	}
	if s := status(t, pool, id); s != "detailed" {
		t.Errorf("status = %s, want detailed (untouched)", s)
	}
}

func TestHandleContentErrorGivesUp(t *testing.T) {
	pool := testpg.New(t)
	f := newFake()
	m := newMatcher(pool, f)
	m.GiveUpAfter = 3
	id := insertVacancy(t, pool, "detailed", "Go")
	ok := insertVacancy(t, pool, "detailed", "Go 2")
	f.errs[id] = claude.ErrNoToolUse
	f.results[ok] = matching.Result{Score: 70, Verdict: "v", Summary: "s"}

	tests := []struct {
		attempt    int
		wantErr    bool
		wantStatus string
	}{
		{1, true, "detailed"},
		{2, true, "detailed"},
		{3, false, "match_failed"},
	}
	for _, tt := range tests {
		err := m.Handle(context.Background(), syncedEvent(t, tt.attempt, id, ok))
		if (err != nil) != tt.wantErr {
			t.Errorf("attempt %d: err = %v", tt.attempt, err)
		}
		if s := status(t, pool, id); s != tt.wantStatus {
			t.Errorf("attempt %d: status = %s, want %s", tt.attempt, s, tt.wantStatus)
		}
	}
	if s := status(t, pool, ok); s != "approved" {
		t.Errorf("healthy vacancy status = %s, want approved", s)
	}
	if c := f.callCount(ok); c != 1 {
		t.Errorf("healthy vacancy scored %d times", c)
	}
}

func TestHandleBadPayloadIsPermanent(t *testing.T) {
	m := &matching.Matcher{LLM: newFake()}
	err := m.Handle(context.Background(), events.Event{Topic: events.TopicVacanciesSynced, Payload: []byte(`{"vacancy_ids": "x"}`), Attempt: 1})
	if !events.IsPermanent(err) {
		t.Fatalf("err = %v, want permanent", err)
	}
}

func TestProcessBoundedConcurrency(t *testing.T) {
	pool := testpg.New(t)
	f := newFake()
	f.delay = 50 * time.Millisecond
	m := newMatcher(pool, f)
	m.Concurrency = 3
	var ids []int64
	for i := range 10 {
		id := insertVacancy(t, pool, "detailed", fmt.Sprintf("Go %d", i))
		f.results[id] = matching.Result{Score: 61 + i, Verdict: "v", Summary: "s"}
		ids = append(ids, id)
	}
	outs, err := m.Process(context.Background(), ids, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(outs) != 10 {
		t.Errorf("outcomes = %d", len(outs))
	}
	if mx := f.maxSeen.Load(); mx > 3 || mx < 2 {
		t.Errorf("max in-flight = %d, want 2..3", mx)
	}
	for _, id := range ids {
		if countApprovedEvents(t, pool, id) != 1 {
			t.Errorf("vacancy %d not published", id)
		}
	}
}

// End to end through the real bus: publish vacancies.synced, run the matcher consumer.
func TestConsumerEndToEnd(t *testing.T) {
	pool := testpg.New(t)
	f := newFake()
	m := newMatcher(pool, f)
	id := insertVacancy(t, pool, "detailed", "Go")
	f.results[id] = matching.Result{Score: 75, Verdict: "v", Summary: "s"}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := events.Publish(ctx, pool, events.TopicVacanciesSynced, events.VacanciesSynced{SyncRunID: 1, VacancyIDs: []int64{id}}, ""); err != nil {
		t.Fatal(err)
	}
	cctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- (&events.Consumer{Pool: pool, Name: events.ConsumerMatcher, Handler: m.Handle, PollInterval: 100 * time.Millisecond}).Run(cctx)
	}()
	for status(t, pool, id) != "approved" {
		if ctx.Err() != nil {
			t.Fatal("timeout waiting for approval")
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if countApprovedEvents(t, pool, id) != 1 {
		t.Error("match.approved not published")
	}
}
