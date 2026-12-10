package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jobpilot/internal/testpg"
)

const (
	topicFanout = "test.fanout"
	topicSingle = "test.single"
)

func init() {
	Subscriptions[topicFanout] = []string{"t-a", "t-b"}
	Subscriptions[topicSingle] = []string{"t-c"}
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestBackoff(t *testing.T) {
	tests := []struct {
		attempt int
		want    time.Duration
	}{
		{0, 30 * time.Second},
		{1, 30 * time.Second},
		{2, time.Minute},
		{3, 2 * time.Minute},
		{7, 32 * time.Minute},
		{8, time.Hour},
		{1000, time.Hour},
	}
	for _, tc := range tests {
		if got := Backoff(tc.attempt, DefaultRetryBase, DefaultRetryMax); got != tc.want {
			t.Errorf("Backoff(%d) = %v, want %v", tc.attempt, got, tc.want)
		}
	}
}

func TestPermanent(t *testing.T) {
	base := errors.New("boom")
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", Permanent(nil), false},
		{"plain", base, false},
		{"permanent", Permanent(base), true},
		{"wrapped permanent", fmt.Errorf("ctx: %w", Permanent(base)), true},
	}
	for _, tc := range tests {
		if got := IsPermanent(tc.err); got != tc.want {
			t.Errorf("%s: IsPermanent = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !errors.Is(Permanent(base), base) {
		t.Error("Permanent must unwrap to the original error")
	}
}

func TestDecode(t *testing.T) {
	var p CVReady
	ev := Event{Payload: json.RawMessage(`{"vacancy_id":7,"cv_version_id":9,"version":2,"chat_id":1}`)}
	if err := ev.Decode(&p); err != nil || p.VacancyID != 7 || p.Version != 2 {
		t.Fatalf("Decode = %+v, %v", p, err)
	}
	bad := Event{Payload: json.RawMessage(`{"vacancy_id":"x"}`)}
	if err := bad.Decode(&p); !IsPermanent(err) {
		t.Fatalf("bad payload should be a permanent error, got %v", err)
	}
}

func TestPublishUnknownTopic(t *testing.T) {
	if _, err := Publish(context.Background(), nil, "nope", nil, ""); err == nil {
		t.Fatal("expected error for topic without subscribers")
	}
}

// ---- integration (TEST_DATABASE_URL) ----

func deliveryRows(t *testing.T, pool *pgxpool.Pool, eventID int64) map[string]string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT consumer, status FROM deliveries WHERE event_id=$1`, eventID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for rows.Next() {
		var c, s string
		if err := rows.Scan(&c, &s); err != nil {
			t.Fatal(err)
		}
		out[c] = s
	}
	return out
}

func TestPublishFanoutDedupAndTx(t *testing.T) {
	pool := testpg.New(t)
	ctx := context.Background()

	id, err := Publish(ctx, pool, topicFanout, map[string]int{"x": 1}, "k1")
	if err != nil || id == 0 {
		t.Fatalf("publish: %d %v", id, err)
	}
	if got := deliveryRows(t, pool, id); len(got) != 2 || got["t-a"] != "pending" || got["t-b"] != "pending" {
		t.Fatalf("deliveries = %v", got)
	}
	// Duplicate dedup key: no-op.
	id2, err := Publish(ctx, pool, topicFanout, map[string]int{"x": 2}, "k1")
	if err != nil || id2 != 0 {
		t.Fatalf("dup publish = %d, %v; want 0, nil", id2, err)
	}
	// Empty dedup key never dedups; raw payloads pass through.
	for range 2 {
		if id, err := Publish(ctx, pool, topicFanout, json.RawMessage(`{"raw":true}`), ""); err != nil || id == 0 {
			t.Fatalf("publish no-dedup: %d %v", id, err)
		}
	}
	// Rolled-back tx publishes nothing.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Publish(ctx, tx, topicFanout, 1, "k-rollback"); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback(ctx)

	var events, deliveries int
	_ = pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM events), (SELECT count(*) FROM deliveries)`).Scan(&events, &deliveries)
	if events != 3 || deliveries != 6 {
		t.Fatalf("events=%d deliveries=%d, want 3/6", events, deliveries)
	}
	var payload string
	_ = pool.QueryRow(ctx, `SELECT payload::text FROM events WHERE id=$1`, id).Scan(&payload)
	if payload != `{"x": 1}` {
		t.Fatalf("payload = %s", payload)
	}
}

func TestPublishNotifiesOnCommit(t *testing.T) {
	pool := testpg.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig.Copy())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `LISTEN `+pgx.Identifier{ChannelName("t-c")}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	if _, err := Publish(ctx, pool, topicSingle, 1, ""); err != nil {
		t.Fatal(err)
	}
	n, err := conn.WaitForNotification(ctx)
	if err != nil || n.Channel != "events_t-c" {
		t.Fatalf("notification = %+v, %v", n, err)
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func deliveryState(t *testing.T, pool *pgxpool.Pool, eventID int64, consumer string) (status string, attempts int, lastErr *string) {
	t.Helper()
	err := pool.QueryRow(context.Background(),
		`SELECT status, attempts, last_error FROM deliveries WHERE event_id=$1 AND consumer=$2`, eventID, consumer).
		Scan(&status, &attempts, &lastErr)
	if err != nil {
		t.Fatal(err)
	}
	return
}

func runConsumer(t *testing.T, c *Consumer) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	return func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run returned %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Run did not stop")
		}
	}
}

func TestConsumerOutcomes(t *testing.T) {
	type outcome struct {
		status   string
		attempts int
		hasErr   bool
	}
	tests := []struct {
		name        string
		failTimes   int  // fail this many times then succeed (-1 = always)
		permanent   bool // failures are permanent
		panics      bool
		maxAttempts int
		want        outcome
	}{
		{"success via notify", 0, false, false, 3, outcome{"done", 1, false}},
		{"retry then success", 2, false, false, 5, outcome{"done", 3, false}},
		{"exhaust attempts -> dead", -1, false, false, 3, outcome{"dead", 3, true}},
		{"permanent -> dead immediately", -1, true, false, 5, outcome{"dead", 1, true}},
		{"panic is an error", -1, false, true, 2, outcome{"dead", 2, true}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testpg.New(t)
			var calls atomic.Int32
			var seen Event
			c := &Consumer{
				Pool: pool, Name: "t-c", MaxAttempts: tc.maxAttempts, Logger: quiet,
				PollInterval: 30 * time.Millisecond,
				RetryBase:    10 * time.Millisecond, RetryMax: 50 * time.Millisecond,
				Handler: func(ctx context.Context, ev Event) error {
					n := int(calls.Add(1))
					seen = ev
					if tc.panics {
						panic("kaboom")
					}
					if tc.failTimes == -1 || n <= tc.failTimes {
						err := fmt.Errorf("fail %d", n)
						if tc.permanent {
							return Permanent(err)
						}
						return err
					}
					return nil
				},
			}
			if tc.failTimes == 0 {
				c.PollInterval = time.Minute // prove NOTIFY alone wakes the consumer
			}
			stop := runConsumer(t, c)
			time.Sleep(100 * time.Millisecond) // let LISTEN establish
			id, err := Publish(context.Background(), pool, topicSingle, CVFailed{VacancyID: 5}, "")
			if err != nil {
				t.Fatal(err)
			}
			waitFor(t, 15*time.Second, func() bool {
				s, _, _ := deliveryState(t, pool, id, "t-c")
				return s == tc.want.status
			})
			stop()
			s, a, le := deliveryState(t, pool, id, "t-c")
			if s != tc.want.status || a != tc.want.attempts || (le != nil) != tc.want.hasErr {
				t.Fatalf("got status=%s attempts=%d err=%v; want %+v", s, a, le, tc.want)
			}
			if seen.ID != id || seen.Topic != topicSingle {
				t.Fatalf("handler saw %+v", seen)
			}
			var p CVFailed
			if err := seen.Decode(&p); err != nil || p.VacancyID != 5 {
				t.Fatalf("decode = %+v %v", p, err)
			}
		})
	}
}

func TestConsumerLeaseReclaim(t *testing.T) {
	pool := testpg.New(t)
	ctx := context.Background()
	expired, _ := Publish(ctx, pool, topicSingle, 1, "")
	live, _ := Publish(ctx, pool, topicSingle, 2, "")
	// Simulate a crashed worker (expired lease) and a healthy in-flight worker (live lease).
	_, err := pool.Exec(ctx, `UPDATE deliveries SET status='processing', attempts=1,
		locked_until = CASE WHEN event_id=$1 THEN now() - interval '1 minute' ELSE now() + interval '1 hour' END`, expired)
	if err != nil {
		t.Fatal(err)
	}
	var got sync.Map
	c := &Consumer{Pool: pool, Name: "t-c", Logger: quiet, PollInterval: 20 * time.Millisecond,
		Handler: func(ctx context.Context, ev Event) error { got.Store(ev.ID, ev.Attempt); return nil }}
	stop := runConsumer(t, c)
	waitFor(t, 5*time.Second, func() bool { s, _, _ := deliveryState(t, pool, expired, "t-c"); return s == "done" })
	time.Sleep(200 * time.Millisecond)
	stop()
	if a, _ := got.Load(expired); a != 2 {
		t.Fatalf("reclaimed attempt = %v, want 2", a)
	}
	if _, ok := got.Load(live); ok {
		t.Fatal("delivery with a live lease must not be reclaimed")
	}
	if s, _, _ := deliveryState(t, pool, live, "t-c"); s != "processing" {
		t.Fatalf("live lease status = %s", s)
	}
}

func TestConsumerLeaseExpiredTooOftenGoesDead(t *testing.T) {
	pool := testpg.New(t)
	ctx := context.Background()
	id, _ := Publish(ctx, pool, topicSingle, 1, "")
	_, _ = pool.Exec(ctx, `UPDATE deliveries SET status='processing', attempts=3, locked_until=now()-interval '1s'`)
	var called atomic.Bool
	c := &Consumer{Pool: pool, Name: "t-c", Logger: quiet, MaxAttempts: 3, PollInterval: 20 * time.Millisecond,
		Handler: func(ctx context.Context, ev Event) error { called.Store(true); return nil }}
	stop := runConsumer(t, c)
	waitFor(t, 5*time.Second, func() bool { s, _, _ := deliveryState(t, pool, id, "t-c"); return s == "dead" })
	stop()
	if called.Load() {
		t.Fatal("handler must not run past MaxAttempts")
	}
}

func TestConsumerOnDead(t *testing.T) {
	tests := []struct {
		name       string
		leaseDead  bool // simulate a crash on the last attempt (handler never called)
		hookFails  int  // OnDead fails this many times first
		wantCalls  int
		wantStatus string
	}{
		{"lease expired on last attempt", true, 0, 1, "dead"},
		{"lease expired, hook retried until it succeeds", true, 2, 3, "dead"},
		{"handler permanent error", false, 0, 1, "dead"},
		{"handler permanent error, hook failure only logged", false, 1, 1, "dead"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testpg.New(t)
			ctx := context.Background()
			id, _ := Publish(ctx, pool, topicSingle, CVFailed{VacancyID: 7}, "")
			if tc.leaseDead {
				_, _ = pool.Exec(ctx, `UPDATE deliveries SET status='processing', attempts=3, locked_until=now()-interval '1s'`)
			}
			var calls atomic.Int32
			var cause atomic.Value
			c := &Consumer{Pool: pool, Name: "t-c", Logger: quiet, MaxAttempts: 3, PollInterval: 20 * time.Millisecond,
				RetryBase: 10 * time.Millisecond, RetryMax: 20 * time.Millisecond,
				Handler: func(ctx context.Context, ev Event) error { return Permanent(errors.New("boom")) },
				OnDead: func(ctx context.Context, ev Event, err error) error {
					n := int(calls.Add(1))
					var p CVFailed
					if derr := ev.Decode(&p); derr != nil || p.VacancyID != 7 {
						t.Errorf("hook got %+v %v", p, derr)
					}
					cause.Store(err.Error())
					if n <= tc.hookFails {
						return errors.New("hook down")
					}
					return nil
				}}
			stop := runConsumer(t, c)
			waitFor(t, 10*time.Second, func() bool {
				s, _, _ := deliveryState(t, pool, id, "t-c")
				return s == tc.wantStatus && int(calls.Load()) >= tc.wantCalls
			})
			time.Sleep(100 * time.Millisecond)
			stop()
			if got := int(calls.Load()); got != tc.wantCalls {
				t.Fatalf("OnDead calls = %d, want %d", got, tc.wantCalls)
			}
			if tc.leaseDead && !strings.Contains(cause.Load().(string), "lease expired") {
				t.Fatalf("cause = %v", cause.Load())
			}
		})
	}
}

func TestConcurrentConsumersNoDoubleProcessing(t *testing.T) {
	pool := testpg.New(t)
	ctx := context.Background()
	const n = 150
	for i := range n {
		if _, err := Publish(ctx, pool, topicSingle, i, ""); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	counts := map[int64]int{}
	h := func(ctx context.Context, ev Event) error {
		mu.Lock()
		counts[ev.ID]++
		mu.Unlock()
		time.Sleep(time.Millisecond)
		return nil
	}
	var stops []func()
	for range 3 {
		stops = append(stops, runConsumer(t, &Consumer{Pool: pool, Name: "t-c", Handler: h, Concurrency: 4,
			Logger: quiet, PollInterval: 50 * time.Millisecond}))
	}
	waitFor(t, 20*time.Second, func() bool {
		var done int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM deliveries WHERE status='done'`).Scan(&done)
		return done == n
	})
	for _, s := range stops {
		s()
	}
	if len(counts) != n {
		t.Fatalf("processed %d distinct events, want %d", len(counts), n)
	}
	for id, c := range counts {
		if c != 1 {
			t.Fatalf("event %d processed %d times", id, c)
		}
	}
	st, err := Stats(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	var tc ConsumerStats
	for _, s := range st {
		if s.Consumer == "t-c" {
			tc = s
		}
	}
	if tc.Done != n || tc.Pending != 0 || tc.Dead != 0 {
		t.Fatalf("stats = %+v", tc)
	}
}

func TestGracefulShutdownFinishesInFlight(t *testing.T) {
	pool := testpg.New(t)
	ctx := context.Background()
	id, _ := Publish(ctx, pool, topicSingle, 1, "")
	started := make(chan struct{})
	c := &Consumer{Pool: pool, Name: "t-c", Logger: quiet, PollInterval: 20 * time.Millisecond,
		Handler: func(hctx context.Context, ev Event) error {
			close(started)
			select {
			case <-time.After(300 * time.Millisecond):
				return nil
			case <-hctx.Done():
				return hctx.Err()
			}
		}}
	stop := runConsumer(t, c)
	<-started
	stop() // cancel while handler is running; Run must wait for it
	if s, a, _ := deliveryState(t, pool, id, "t-c"); s != "done" || a != 1 {
		t.Fatalf("status=%s attempts=%d, want done/1", s, a)
	}
}

func TestShutdownGraceReleasesDelivery(t *testing.T) {
	pool := testpg.New(t)
	ctx := context.Background()
	id, _ := Publish(ctx, pool, topicSingle, 1, "")
	started := make(chan struct{})
	c := &Consumer{Pool: pool, Name: "t-c", Logger: quiet, PollInterval: 20 * time.Millisecond,
		ShutdownGrace: 50 * time.Millisecond,
		Handler: func(hctx context.Context, ev Event) error {
			close(started)
			<-hctx.Done()
			return hctx.Err()
		}}
	stop := runConsumer(t, c)
	<-started
	stop()
	if s, a, _ := deliveryState(t, pool, id, "t-c"); s != "pending" || a != 0 {
		t.Fatalf("status=%s attempts=%d, want pending/0", s, a)
	}
}

func TestRetryDeadAndStats(t *testing.T) {
	pool := testpg.New(t)
	ctx := context.Background()
	id, _ := Publish(ctx, pool, topicFanout, 1, "")
	_, _ = pool.Exec(ctx, `UPDATE deliveries SET status='dead', attempts=8 WHERE consumer='t-a'`)
	st, err := Stats(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]ConsumerStats{}
	for _, s := range st {
		m[s.Consumer] = s
	}
	if m["t-a"].Dead != 1 || m["t-b"].Pending != 1 {
		t.Fatalf("stats = %+v", st)
	}
	if _, ok := m[ConsumerMatcher]; !ok {
		t.Fatal("subscribed consumers must appear in stats even with no deliveries")
	}
	n, err := RetryDead(ctx, pool, "t-a")
	if err != nil || n != 1 {
		t.Fatalf("RetryDead = %d, %v", n, err)
	}
	if s, a, _ := deliveryState(t, pool, id, "t-a"); s != "pending" || a != 0 {
		t.Fatalf("after RetryDead status=%s attempts=%d", s, a)
	}
}
