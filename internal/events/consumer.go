package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"runtime/debug"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Consumer defaults.
const (
	DefaultConcurrency   = 1
	DefaultMaxAttempts   = 8
	DefaultLease         = 10 * time.Minute
	DefaultPollInterval  = 5 * time.Second
	DefaultRetryBase     = 30 * time.Second
	DefaultRetryMax      = time.Hour
	DefaultShutdownGrace = 30 * time.Second
)

// Consumer claims and processes deliveries for one consumer name.
// Zero-valued optional fields take the defaults above.
type Consumer struct {
	Pool        *pgxpool.Pool
	Name        string // one of the Consumer* constants
	Handler     Handler
	Concurrency int // parallel handlers
	MaxAttempts int // attempts before a delivery goes dead
	Logger      *slog.Logger

	Lease         time.Duration // how long a claimed delivery is locked; expired leases are reclaimed
	PollInterval  time.Duration // fallback poll when no NOTIFY arrives
	RetryBase     time.Duration // backoff after attempt n = RetryBase * 2^(n-1), capped at RetryMax
	RetryMax      time.Duration
	ShutdownGrace time.Duration // after ctx is cancelled, in-flight handlers get this long before their ctx is cancelled

	// OnDead, if set, is called whenever a delivery goes dead, with the event and the cause.
	// It is the only notification for a delivery whose lease expired on its last attempt
	// (the process was killed mid-handler): the Handler is not called again for it. If OnDead
	// fails in that case, the delivery is retried later (OnDead is called again) instead of dying.
	OnDead func(ctx context.Context, ev Event, cause error) error
}

// ErrLeaseExpired is the cause passed to OnDead when a delivery's lease expired on its last
// attempt (the process died mid-handler) and the handler is not called again.
var ErrLeaseExpired = errors.New("events: lease expired")

type delivery struct {
	id int64
	ev Event
}

func (c *Consumer) defaults() {
	if c.Concurrency <= 0 {
		c.Concurrency = DefaultConcurrency
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = DefaultMaxAttempts
	}
	if c.Lease <= 0 {
		c.Lease = DefaultLease
	}
	if c.PollInterval <= 0 {
		c.PollInterval = DefaultPollInterval
	}
	if c.RetryBase <= 0 {
		c.RetryBase = DefaultRetryBase
	}
	if c.RetryMax <= 0 {
		c.RetryMax = DefaultRetryMax
	}
	if c.ShutdownGrace <= 0 {
		c.ShutdownGrace = DefaultShutdownGrace
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	c.Logger = c.Logger.With("consumer", c.Name)
}

// Backoff returns the retry delay after the given (1-based) failed attempt.
func Backoff(attempt int, base, max time.Duration) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	f := float64(base) * math.Pow(2, float64(attempt-1))
	if f >= float64(max) || math.IsInf(f, 0) {
		return max
	}
	return time.Duration(f)
}

// Run blocks until ctx is cancelled, processing deliveries. It wakes on NOTIFY
// (dedicated LISTEN connection) and also polls every PollInterval. On cancellation it stops
// claiming, waits for in-flight handlers (up to ShutdownGrace) and returns nil.
func (c *Consumer) Run(ctx context.Context) error {
	if c.Pool == nil || c.Name == "" || c.Handler == nil {
		return errors.New("events: Consumer needs Pool, Name and Handler")
	}
	c.defaults()

	// Handlers run on a context that survives ctx cancellation for ShutdownGrace.
	hctx, hcancel := context.WithCancel(context.WithoutCancel(ctx))
	defer hcancel()

	wake := make(chan struct{}, 1)
	signal := func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}

	var lwg sync.WaitGroup
	lwg.Add(1)
	go func() { defer lwg.Done(); c.listen(ctx, signal) }()
	defer lwg.Wait()

	sem := make(chan struct{}, c.Concurrency)
	var wg sync.WaitGroup
	ticker := time.NewTicker(c.PollInterval)
	defer ticker.Stop()

	c.Logger.Info("events: consumer started", "concurrency", c.Concurrency)
	for {
		free := c.Concurrency - len(sem)
		claimed := 0
		if free > 0 && ctx.Err() == nil {
			ds, err := c.claim(ctx, free)
			if err != nil && ctx.Err() == nil {
				c.Logger.Error("events: claim failed", "err", err)
			}
			claimed = len(ds)
			for _, d := range ds {
				sem <- struct{}{}
				wg.Add(1)
				go func(d delivery) {
					defer wg.Done()
					defer func() { <-sem; signal() }()
					c.process(hctx, d)
				}(d)
			}
		}
		if claimed > 0 && claimed == free {
			continue // there may be more ready right now
		}
		select {
		case <-ctx.Done():
			c.Logger.Info("events: consumer stopping, waiting for in-flight handlers")
			done := make(chan struct{})
			go func() { wg.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(c.ShutdownGrace):
				c.Logger.Warn("events: shutdown grace elapsed, cancelling handlers")
				hcancel()
				<-done
			}
			return nil
		case <-wake:
		case <-ticker.C:
		}
	}
}

// listen keeps a dedicated connection LISTENing on the consumer channel and calls
// signal on every notification (and after reconnecting, to catch anything missed).
func (c *Consumer) listen(ctx context.Context, signal func()) {
	channel := pgx.Identifier{ChannelName(c.Name)}.Sanitize()
	delay := time.Second
	for ctx.Err() == nil {
		err := func() error {
			conn, err := pgx.ConnectConfig(ctx, c.Pool.Config().ConnConfig.Copy())
			if err != nil {
				return err
			}
			defer conn.Close(context.WithoutCancel(ctx))
			if _, err := conn.Exec(ctx, "LISTEN "+channel); err != nil {
				return err
			}
			delay = time.Second
			signal()
			for {
				if _, err := conn.WaitForNotification(ctx); err != nil {
					return err
				}
				signal()
			}
		}()
		if ctx.Err() != nil {
			return
		}
		c.Logger.Warn("events: listen connection lost, falling back to polling", "err", err, "retry_in", delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, 30*time.Second)
	}
}

const claimSQL = `
UPDATE deliveries d
SET status = 'processing',
    locked_until = now() + make_interval(secs => $3),
    attempts = d.attempts + 1,
    updated_at = now()
FROM events e
WHERE e.id = d.event_id
  AND d.id IN (
	SELECT id FROM deliveries
	WHERE consumer = $1
	  AND ((status = 'pending' AND run_after <= now())
	    OR (status = 'processing' AND locked_until < now()))
	ORDER BY run_after, id
	LIMIT $2
	FOR UPDATE SKIP LOCKED)
RETURNING d.id, d.attempts, e.id, e.topic, e.payload, e.created_at`

func (c *Consumer) claim(ctx context.Context, limit int) ([]delivery, error) {
	rows, err := c.Pool.Query(ctx, claimSQL, c.Name, limit, c.Lease.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []delivery
	for rows.Next() {
		var d delivery
		var payload []byte
		if err := rows.Scan(&d.id, &d.ev.Attempt, &d.ev.ID, &d.ev.Topic, &payload, &d.ev.CreatedAt); err != nil {
			return nil, err
		}
		d.ev.Payload = payload
		out = append(out, d)
	}
	return out, rows.Err()
}

func (c *Consumer) process(ctx context.Context, d delivery) {
	log := c.Logger.With("event_id", d.ev.ID, "topic", d.ev.Topic, "delivery_id", d.id, "attempt", d.ev.Attempt)

	var (
		err       error
		leaseDead bool // the handler is not called: the delivery dies here
		hookErr   error
	)
	if d.ev.Attempt > c.MaxAttempts {
		// Only reachable via lease expiry (e.g. the process crashed mid-handler repeatedly).
		leaseDead = true
		err = Permanent(fmt.Errorf("%w after %d attempts", ErrLeaseExpired, d.ev.Attempt-1))
		hookErr = c.dead(ctx, d.ev, err)
	} else {
		err = c.call(ctx, d.ev)
	}

	// Status updates must land even during shutdown.
	uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	var uerr error
	switch {
	case err == nil:
		_, uerr = c.Pool.Exec(uctx, `
			UPDATE deliveries SET status = 'done', locked_until = NULL, last_error = NULL, updated_at = now()
			WHERE id = $1 AND attempts = $2 AND status = 'processing'`, d.id, d.ev.Attempt)
		log.Debug("events: handled")
	case ctx.Err() != nil && errors.Is(err, context.Canceled):
		// Shutdown interrupted the handler: release without counting the attempt.
		_, uerr = c.Pool.Exec(uctx, `
			UPDATE deliveries SET status = 'pending', attempts = attempts - 1, run_after = now(),
			       locked_until = NULL, updated_at = now()
			WHERE id = $1 AND attempts = $2 AND status = 'processing'`, d.id, d.ev.Attempt)
		log.Warn("events: handler interrupted by shutdown, released")
	case leaseDead && hookErr != nil:
		// The dead-letter hook could not run: keep the delivery alive so it is called again.
		backoff := Backoff(min(d.ev.Attempt, 6), c.RetryBase, c.RetryMax)
		_, uerr = c.Pool.Exec(uctx, `
			UPDATE deliveries SET status = 'pending', locked_until = NULL, last_error = $3,
			       run_after = now() + make_interval(secs => $4), updated_at = now()
			WHERE id = $1 AND attempts = $2 AND status = 'processing'`, d.id, d.ev.Attempt,
			truncate("on-dead hook: "+hookErr.Error(), 4000), backoff.Seconds())
		log.Error("events: on-dead hook failed, will retry", "err", hookErr, "retry_in", backoff)
	case IsPermanent(err) || d.ev.Attempt >= c.MaxAttempts:
		_, uerr = c.Pool.Exec(uctx, `
			UPDATE deliveries SET status = 'dead', locked_until = NULL, last_error = $3, updated_at = now()
			WHERE id = $1 AND attempts = $2 AND status = 'processing'`, d.id, d.ev.Attempt, truncate(err.Error(), 4000))
		log.Error("events: delivery dead", "err", err)
		if !leaseDead {
			if herr := c.dead(uctx, d.ev, err); herr != nil {
				log.Error("events: on-dead hook failed", "err", herr)
			}
		}
	default:
		backoff := Backoff(d.ev.Attempt, c.RetryBase, c.RetryMax)
		_, uerr = c.Pool.Exec(uctx, `
			UPDATE deliveries SET status = 'pending', locked_until = NULL, last_error = $3,
			       run_after = now() + make_interval(secs => $4), updated_at = now()
			WHERE id = $1 AND attempts = $2 AND status = 'processing'`, d.id, d.ev.Attempt, truncate(err.Error(), 4000), backoff.Seconds())
		log.Warn("events: handler failed, will retry", "err", err, "retry_in", backoff)
	}
	if uerr != nil {
		log.Error("events: update delivery status failed (lease will expire and it will be retried)", "err", uerr)
	}
}

// dead runs the OnDead hook (if any), converting a panic into an error.
func (c *Consumer) dead(ctx context.Context, ev Event, cause error) (err error) {
	if c.OnDead == nil {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
		}
	}()
	return c.OnDead(ctx, ev, cause)
}

// call runs the handler, converting a panic into an error.
func (c *Consumer) call(ctx context.Context, ev Event) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
		}
	}()
	return c.Handler(ctx, ev)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
