package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Querier is satisfied by pgx.Tx, *pgxpool.Pool, *pgxpool.Conn and *pgx.Conn.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

var (
	_ Querier = (*pgxpool.Pool)(nil)
	_ Querier = (pgx.Tx)(nil)
)

// Event is what a Handler receives.
type Event struct {
	ID        int64
	Topic     string
	Payload   json.RawMessage
	Attempt   int // 1 on the first delivery attempt
	CreatedAt time.Time
}

// Decode unmarshals the payload into v.
func (e Event) Decode(v any) error {
	if err := json.Unmarshal(e.Payload, v); err != nil {
		return Permanent(fmt.Errorf("events: decode %s #%d: %w", e.Topic, e.ID, err))
	}
	return nil
}

// Handler processes one event. A returned error retries with backoff;
// Permanent(err) sends the delivery straight to dead.
type Handler func(ctx context.Context, ev Event) error

type permanentError struct{ err error }

func (p permanentError) Error() string { return "permanent: " + p.err.Error() }
func (p permanentError) Unwrap() error { return p.err }

// Permanent marks err as non-retryable. Permanent(nil) returns nil.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanentError{err}
}

// IsPermanent reports whether err (or anything it wraps) was marked Permanent.
func IsPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p)
}

// ChannelName is the NOTIFY channel a consumer listens on.
func ChannelName(consumer string) string { return "events_" + consumer }

// publishSQL is one statement, so it is atomic even when q is a pool:
// insert the event (dedup on dedup_key), one delivery per consumer, and pg_notify each
// consumer channel (delivered by Postgres only when the surrounding tx commits).
const publishSQL = `
WITH ev AS (
	INSERT INTO events (topic, dedup_key, payload)
	VALUES ($1, NULLIF($2, ''), $3::jsonb)
	ON CONFLICT (dedup_key) DO NOTHING
	RETURNING id
), d AS (
	INSERT INTO deliveries (event_id, consumer)
	SELECT ev.id, c FROM ev, unnest($4::text[]) AS c
	RETURNING consumer
), n AS (
	SELECT pg_notify('events_' || consumer, '') FROM d
)
SELECT ev.id, (SELECT count(*) FROM n) FROM ev`

// Publish stores an event and fans it out to every consumer in Subscriptions[topic].
// Pass a pgx.Tx to publish atomically with your data (transactional outbox).
// dedupKey "" means no dedup; a duplicate dedupKey is a no-op returning (0, nil).
// payload may be a struct (marshalled to JSON), json.RawMessage or []byte (used as-is).
func Publish(ctx context.Context, q Querier, topic string, payload any, dedupKey string) (int64, error) {
	consumers := Subscriptions[topic]
	if len(consumers) == 0 {
		return 0, fmt.Errorf("events: no subscribers for topic %q", topic)
	}
	var body []byte
	switch p := payload.(type) {
	case json.RawMessage:
		body = p
	case []byte:
		body = p
	default:
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, fmt.Errorf("events: marshal %s payload: %w", topic, err)
		}
		body = b
	}
	if len(body) == 0 {
		body = []byte("null")
	}
	var id, notified int64
	err := q.QueryRow(ctx, publishSQL, topic, dedupKey, string(body), consumers).Scan(&id, &notified)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil // duplicate dedup_key
	}
	if err != nil {
		return 0, fmt.Errorf("events: publish %s: %w", topic, err)
	}
	return id, nil
}

// ConsumerStats are delivery counts for one consumer.
type ConsumerStats struct {
	Consumer   string
	Pending    int // waiting, including scheduled retries
	Retrying   int // subset of Pending with attempts > 0
	Processing int
	Done       int
	Dead       int
}

// Stats returns per-consumer delivery counts, sorted by consumer name.
// Every consumer in Subscriptions appears even if it has no deliveries.
func Stats(ctx context.Context, q Querier) ([]ConsumerStats, error) {
	rows, err := q.Query(ctx, `
		SELECT consumer,
		       count(*) FILTER (WHERE status = 'pending'),
		       count(*) FILTER (WHERE status = 'pending' AND attempts > 0),
		       count(*) FILTER (WHERE status = 'processing'),
		       count(*) FILTER (WHERE status = 'done'),
		       count(*) FILTER (WHERE status = 'dead')
		FROM deliveries GROUP BY consumer`)
	if err != nil {
		return nil, fmt.Errorf("events: stats: %w", err)
	}
	defer rows.Close()
	byName := map[string]ConsumerStats{}
	for rows.Next() {
		var s ConsumerStats
		if err := rows.Scan(&s.Consumer, &s.Pending, &s.Retrying, &s.Processing, &s.Done, &s.Dead); err != nil {
			return nil, err
		}
		byName[s.Consumer] = s
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, cs := range Subscriptions {
		for _, c := range cs {
			if _, ok := byName[c]; !ok {
				byName[c] = ConsumerStats{Consumer: c}
			}
		}
	}
	out := make([]ConsumerStats, 0, len(byName))
	for _, s := range byName {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Consumer < out[j].Consumer })
	return out, nil
}

// RetryDead moves a consumer's dead deliveries back to pending with a fresh attempt count
// and notifies the consumer. Returns how many were requeued.
func RetryDead(ctx context.Context, q Querier, consumer string) (int64, error) {
	var n, notified int64
	err := q.QueryRow(ctx, `
		WITH r AS (
			UPDATE deliveries SET status = 'pending', attempts = 0, run_after = now(),
			       locked_until = NULL, updated_at = now()
			WHERE consumer = $1 AND status = 'dead'
			RETURNING id
		), n AS (
			SELECT pg_notify($2, '') WHERE EXISTS (SELECT 1 FROM r)
		)
		SELECT (SELECT count(*) FROM r), (SELECT count(*) FROM n)`, consumer, ChannelName(consumer)).Scan(&n, &notified)
	if err != nil {
		return 0, fmt.Errorf("events: retry dead: %w", err)
	}
	return n, nil
}
