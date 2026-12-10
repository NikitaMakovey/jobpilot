package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jobpilot/internal/budget"
	"jobpilot/internal/events"
	"jobpilot/internal/hirify"
)

// Kind is the sync_runs.kind.
type Kind string

const (
	KindInit     Kind = "init"
	KindPeriodic Kind = "periodic"
	KindManual   Kind = "manual"
)

// Run statuses (sync_runs.status).
const (
	RunRunning = "running"
	RunDone    = "done"
	RunPartial = "partial" // read budget/quota exhausted or some reads failed: backlog left for later runs
	RunFailed  = "failed"
)

// Defaults.
const (
	DefaultManualPoll  = 30 * time.Second
	DefaultMaxPages    = 100
	DefaultMaxFailures = 3 // consecutive unexplained read failures before a run aborts
)

// lockKey is the advisory lock that makes one syncer instance the active one.
const lockKey = `hashtext('jobpilot.syncer')`

// Hirify is the subset of *hirify.Client the syncer uses.
type Hirify interface {
	Search(ctx context.Context, filters map[string]string, page, perPage int) (hirify.Page, error)
	Read(ctx context.Context, vacancyID int64) (hirify.Vacancy, hirify.Quota, error)
}

// Syncer runs init, periodic and manual syncs.
type Syncer struct {
	Pool            *pgxpool.Pool
	Hirify          Hirify
	Search          SearchConfig
	DailyReadBudget int           // local cap on vacancy reads per UTC day (hirify_usage 'read')
	Interval        time.Duration // periodic sync interval
	InitOnStart     bool          // run the init backfill until one has finished with status done
	ManualPoll      time.Duration // kv sync_requested poll interval (default 30s)
	MaxPages        int           // safety cap on pages per run (default 100)
	Logger          *slog.Logger
	Now             func() time.Time // for tests; default time.Now
}

// Result summarizes one run; it is also stored as kv syncer.last_run.
type Result struct {
	RunID        int64     `json:"run_id"`
	Kind         Kind      `json:"kind"`
	Period       string    `json:"period"`
	Status       string    `json:"status"`
	Error        string    `json:"error,omitempty"`
	Pages        int       `json:"pages"`
	CardsSeen    int       `json:"cards_seen"`
	NewVacancies int       `json:"new_vacancies"`
	ReadsUsed    int       `json:"reads_used"` // reads that spent a Hirify open
	Detailed     int       `json:"detailed"`   // announced via vacancies.synced
	TooOld       int       `json:"too_old"`
	Duplicates   int       `json:"duplicates"`
	Skipped      int       `json:"skipped"`     // new cards with has_applied/in_tracker
	Unavailable  int       `json:"unavailable"` // 404 on read
	ReadFailures int       `json:"read_failures"`
	Events       int       `json:"events"`
	Exhausted    bool      `json:"exhausted"` // read budget/quota ran out
	FinishedAt   time.Time `json:"finished_at"`
}

func (s *Syncer) defaults() {
	if s.Logger == nil {
		s.Logger = slog.Default()
	}
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.ManualPoll <= 0 {
		s.ManualPoll = DefaultManualPoll
	}
	if s.MaxPages <= 0 {
		s.MaxPages = DefaultMaxPages
	}
	if s.Interval <= 0 {
		s.Interval = 30 * time.Minute
	}
	if s.Search.PerPage <= 0 {
		s.Search.PerPage = DefaultPerPage
	}
}

// Run is the service loop: it waits to become the single active syncer (advisory lock), marks
// runs left 'running' by a crash as failed, then runs the init backfill (while none is done and
// InitOnStart) or a periodic sync immediately and every Interval, and a manual sync whenever
// kv sync_requested appears. Run errors are logged, not returned. Returns nil when ctx ends.
func (s *Syncer) Run(ctx context.Context) error {
	s.defaults()
	conn, err := s.lock(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = conn.Exec(uctx, `SELECT pg_advisory_unlock(`+lockKey+`)`)
		conn.Release()
	}()

	if tag, err := s.Pool.Exec(ctx, `UPDATE sync_runs SET status = 'failed', error = 'interrupted (syncer restarted)',
		finished_at = now() WHERE status = 'running'`); err != nil {
		s.Logger.ErrorContext(ctx, "syncer: recover stale runs", "err", err)
	} else if n := tag.RowsAffected(); n > 0 {
		s.Logger.WarnContext(ctx, "syncer: marked interrupted runs failed", "count", n)
	}

	s.scheduled(ctx)
	tick := time.NewTicker(s.Interval)
	defer tick.Stop()
	poll := time.NewTicker(s.ManualPoll)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			s.scheduled(ctx)
		case <-poll.C:
			ok, period, err := takeManualRequest(ctx, s.Pool)
			if err != nil {
				s.Logger.ErrorContext(ctx, "syncer: manual request", "err", err)
				continue
			}
			if ok {
				s.logRun(ctx, KindManual, period)
				tick.Reset(s.Interval)
			}
		}
	}
}

// scheduled runs the init backfill while it is not done (and InitOnStart), else a periodic sync.
func (s *Syncer) scheduled(ctx context.Context) {
	kind := KindPeriodic
	if s.InitOnStart {
		done, err := s.InitDone(ctx)
		if err != nil {
			s.Logger.ErrorContext(ctx, "syncer: init check", "err", err)
			return
		}
		if !done {
			kind = KindInit
		}
	}
	s.logRun(ctx, kind, "")
}

func (s *Syncer) logRun(ctx context.Context, kind Kind, period string) {
	res, err := s.RunOnce(ctx, kind, period)
	attrs := []any{"run_id", res.RunID, "kind", res.Kind, "period", res.Period, "status", res.Status,
		"pages", res.Pages, "cards_seen", res.CardsSeen, "new", res.NewVacancies, "reads_used", res.ReadsUsed,
		"detailed", res.Detailed, "too_old", res.TooOld, "duplicates", res.Duplicates, "skipped", res.Skipped,
		"events", res.Events, "exhausted", res.Exhausted}
	if err != nil {
		if ctx.Err() != nil {
			s.Logger.WarnContext(ctx, "syncer: run interrupted", attrs...)
			return
		}
		s.Logger.ErrorContext(ctx, "syncer: run failed", append(attrs, "err", err)...)
		return
	}
	s.Logger.InfoContext(ctx, "syncer: run finished", attrs...)
}

func (s *Syncer) lock(ctx context.Context) (*pgxpool.Conn, error) {
	for {
		conn, err := s.Pool.Acquire(ctx)
		if err != nil {
			return nil, fmt.Errorf("syncer: acquire lock conn: %w", err)
		}
		var ok bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(`+lockKey+`)`).Scan(&ok); err != nil {
			conn.Release()
			return nil, fmt.Errorf("syncer: advisory lock: %w", err)
		}
		if ok {
			return conn, nil
		}
		conn.Release()
		s.Logger.InfoContext(ctx, "syncer: another syncer is active; waiting")
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(s.ManualPoll):
		}
	}
}

// InitDone reports whether an init run has finished with status done.
func (s *Syncer) InitDone(ctx context.Context) (bool, error) {
	var done bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sync_runs WHERE kind = 'init' AND status = 'done')`).Scan(&done)
	if err != nil {
		return false, fmt.Errorf("syncer: init done check: %w", err)
	}
	return done, nil
}

// periodWindows are the Hirify period filters, narrowest first, with the window they cover.
var periodWindows = []struct {
	name   string
	window time.Duration
}{
	{"day", 24 * time.Hour},
	{"three_days", 72 * time.Hour},
	{"week", 7 * 24 * time.Hour},
	{"month", 30 * 24 * time.Hour},
}

// catchUpSlack is added to the gap so a run that started just under a window ago is still covered.
const catchUpSlack = time.Hour

// CatchUpPeriod returns the narrowest period that is at least base and covers gap (+ slack).
// A gap beyond a month returns "month" (the widest Hirify offers). gap <= 0 (no earlier
// successful run known) returns base.
func CatchUpPeriod(base string, gap time.Duration) string {
	if gap <= 0 {
		return base
	}
	gap += catchUpSlack
	baseSeen := false
	for _, p := range periodWindows {
		if p.name == base {
			baseSeen = true
		}
		if baseSeen && p.window >= gap {
			return p.name
		}
	}
	if !baseSeen {
		return base
	}
	return periodWindows[len(periodWindows)-1].name
}

// catchUpPeriod widens the periodic period after downtime: it covers the time since the last
// run that finished done/partial (cards of a partial run are all stored; only reads were
// deferred), so vacancies published while the syncer was down or failing are not skipped.
func (s *Syncer) catchUpPeriod(ctx context.Context) (string, error) {
	var last *time.Time
	if err := s.Pool.QueryRow(ctx, `SELECT max(started_at) FROM sync_runs WHERE status IN ('done', 'partial')`).Scan(&last); err != nil {
		return "", fmt.Errorf("syncer: last successful run: %w", err)
	}
	base := s.Search.PeriodicPeriod
	if last == nil {
		return base, nil
	}
	gap := s.Now().Sub(*last)
	p := CatchUpPeriod(base, gap)
	if p != base {
		s.Logger.WarnContext(ctx, "syncer: catching up after a gap since the last successful run",
			"since", last.UTC(), "gap", gap.Round(time.Minute), "period", p)
		if gap+catchUpSlack > periodWindows[len(periodWindows)-1].window {
			s.Logger.WarnContext(ctx, "syncer: gap is longer than the widest Hirify period; older vacancies may be missed")
		}
	}
	return p, nil
}

// run is the state of one sync pass.
type run struct {
	s          *Syncer
	res        Result
	cutoff     *time.Time
	exhausted  bool
	skip       map[int64]bool // vacancies whose read failed this run
	failStreak int
	batch      int
}

// RunOnce executes one sync pass of the given kind. period "" means the init period for init
// runs; for periodic/manual runs the periodic period, widened by CatchUpPeriod to cover the time
// since the last successful run (e.g. three_days after two days of downtime). The run is recorded in sync_runs (counters, status, error) whatever the outcome.
// Not safe to call concurrently with another RunOnce on the same database (Run serializes).
func (s *Syncer) RunOnce(ctx context.Context, kind Kind, period string) (Result, error) {
	s.defaults()
	if period == "" {
		switch kind {
		case KindInit:
			period = s.Search.InitPeriod
		default:
			p, err := s.catchUpPeriod(ctx)
			if err != nil {
				return Result{Kind: kind}, err
			}
			period = p
		}
	}
	r := &run{s: s, skip: map[int64]bool{}, res: Result{Kind: kind, Period: period}}
	if kind == KindInit {
		r.cutoff = s.Search.Cutoff(s.Now())
	}
	if err := s.Pool.QueryRow(ctx, `INSERT INTO sync_runs (kind, period, cutoff_at) VALUES ($1, $2, $3) RETURNING id`,
		string(kind), period, r.cutoff).Scan(&r.res.RunID); err != nil {
		return r.res, fmt.Errorf("syncer: start run: %w", err)
	}

	err := r.execute(ctx)

	switch {
	case err != nil:
		r.res.Status = RunFailed
		r.res.Error = err.Error()
	case r.exhausted || len(r.skip) > 0:
		r.res.Status = RunPartial
	default:
		r.res.Status = RunDone
	}
	r.res.Exhausted = r.exhausted
	r.res.FinishedAt = s.Now().UTC()
	if ferr := r.finish(ctx); ferr != nil {
		err = errors.Join(err, ferr)
	}
	return r.res, err
}

func (r *run) execute(ctx context.Context) error {
	s := r.s
	filters := s.Search.FiltersFor(r.res.Period)
	for page := 1; page <= s.MaxPages; page++ {
		p, err := s.Hirify.Search(ctx, filters, page, s.Search.PerPage)
		if err != nil {
			return fmt.Errorf("search page %d: %w", page, err)
		}
		if len(p.Cards) == 0 {
			break
		}
		r.res.Pages++
		newCount, ids, err := r.storeCards(ctx, p.Cards)
		if err != nil {
			return err
		}

		if !r.exhausted {
			items, err := pendingByHirifyIDs(ctx, s.Pool, ids, r.skipIDs())
			if err != nil {
				return err
			}
			if err := r.readBatch(ctx, items, fmt.Sprintf("synced:%d:%d", r.res.RunID, page)); err != nil {
				return err
			}
		}

		if r.res.Kind == KindInit {
			if r.exhausted {
				// Without reads the cutoff cannot be checked; the next init run resumes.
				break
			}
			if r.cutoff != nil {
				older, err := pageAllOlder(ctx, s.Pool, ids, *r.cutoff)
				if err != nil {
					return err
				}
				if older {
					break
				}
			}
		} else if newCount == 0 {
			break
		}
		if p.LastPage > 0 && page >= p.LastPage {
			break
		}
	}

	// Drain the backlog left by earlier runs (oldest first).
	for !r.exhausted {
		items, err := oldestPending(ctx, s.Pool, s.Search.PerPage, r.skipIDs())
		if err != nil {
			return err
		}
		if len(items) == 0 {
			break
		}
		r.batch++
		if err := r.readBatch(ctx, items, fmt.Sprintf("synced:%d:backlog-%d", r.res.RunID, r.batch)); err != nil {
			return err
		}
	}
	return nil
}

// storeCards upserts one page of cards in a transaction. Returns how many were new and the
// page's hirify ids in order.
func (r *run) storeCards(ctx context.Context, cards []hirify.Card) (int, []int64, error) {
	ids := make([]int64, 0, len(cards))
	newCount := 0
	err := pgx.BeginFunc(ctx, r.s.Pool, func(tx pgx.Tx) error {
		for _, c := range cards {
			u, err := upsertCard(ctx, tx, r.res.RunID, c)
			if err != nil {
				return err
			}
			ids = append(ids, c.VacancyID)
			if u.Inserted {
				newCount++
				if u.Status == StatusSkipped {
					r.res.Skipped++
				}
			}
		}
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	r.res.CardsSeen += len(cards)
	r.res.NewVacancies += newCount
	return newCount, ids, nil
}

func (r *run) skipIDs() []int64 { return slices.Collect(maps.Keys(r.skip)) }

type readResult struct {
	item pendingItem
	v    hirify.Vacancy
}

// readBatch reads the full vacancies (within budget) and stores them in one transaction that
// also publishes vacancies.synced for the ones that became detailed.
func (r *run) readBatch(ctx context.Context, items []pendingItem, dedupKey string) error {
	var got []readResult
	for _, it := range items {
		if r.exhausted {
			break
		}
		v, ok, err := r.readOne(ctx, it)
		if err != nil {
			// Keep what was already read (reads repeated the same day are free anyway).
			if serr := r.store(ctx, got, dedupKey); serr != nil {
				return errors.Join(err, serr)
			}
			return err
		}
		if ok {
			got = append(got, readResult{item: it, v: v})
		}
	}
	return r.store(ctx, got, dedupKey)
}

func (r *run) store(ctx context.Context, got []readResult, dedupKey string) error {
	if len(got) == 0 {
		return nil
	}
	var announce []int64
	var tooOld, dups int
	err := pgx.BeginFunc(ctx, r.s.Pool, func(tx pgx.Tx) error {
		announce, tooOld, dups = nil, 0, 0
		for _, g := range got {
			status, pub, err := applyDetails(ctx, tx, g.item, g.v)
			if err != nil {
				return err
			}
			switch {
			case pub:
				announce = append(announce, g.item.ID)
			case status == StatusTooOld:
				tooOld++
			case status == StatusDuplicate:
				dups++
			}
		}
		if len(announce) == 0 {
			return nil
		}
		_, err := events.Publish(ctx, tx, events.TopicVacanciesSynced,
			events.VacanciesSynced{SyncRunID: r.res.RunID, VacancyIDs: announce}, dedupKey)
		return err
	})
	if err != nil {
		return fmt.Errorf("syncer: store batch %s: %w", dedupKey, err)
	}
	r.res.Detailed += len(announce)
	r.res.TooOld += tooOld
	r.res.Duplicates += dups
	if len(announce) > 0 {
		r.res.Events++
	}
	return nil
}

// readOne takes one unit of the local read budget and reads the vacancy.
// ok=false without error means "not read" (budget/quota exhausted, 404, or a skipped failure).
func (r *run) readOne(ctx context.Context, it pendingItem) (hirify.Vacancy, bool, error) {
	s := r.s
	took, err := budget.HirifyTake(ctx, s.Pool, budget.ActionRead, s.DailyReadBudget)
	if err != nil {
		return hirify.Vacancy{}, false, err
	}
	if !took {
		s.Logger.WarnContext(ctx, "syncer: local daily read budget exhausted", "budget", s.DailyReadBudget)
		r.exhausted = true
		return hirify.Vacancy{}, false, nil
	}
	v, q, err := s.Hirify.Read(ctx, it.HirifyID)
	if err != nil {
		if ctx.Err() != nil {
			return hirify.Vacancy{}, false, ctx.Err()
		}
		refusal := errors.Is(err, hirify.ErrQuotaExhausted) || errors.Is(err, hirify.ErrNotFound) ||
			errors.Is(err, hirify.ErrUnauthorized) || errors.Is(err, hirify.ErrRateLimited)
		if refusal { // Hirify did not count it
			if rerr := budget.HirifyRefund(ctx, s.Pool, budget.ActionRead); rerr != nil {
				s.Logger.WarnContext(ctx, "syncer: refund read", "err", rerr)
			}
		}
		switch {
		case errors.Is(err, hirify.ErrQuotaExhausted):
			s.Logger.WarnContext(ctx, "syncer: hirify read quota exhausted", "err", err)
			r.exhausted = true
			return hirify.Vacancy{}, false, nil
		case errors.Is(err, hirify.ErrNotFound):
			r.res.Unavailable++
			return hirify.Vacancy{}, false, markUnavailable(ctx, s.Pool, it.ID)
		case errors.Is(err, hirify.ErrUnauthorized):
			return hirify.Vacancy{}, false, fmt.Errorf("read %d: %w", it.HirifyID, err)
		}
		r.skip[it.ID] = true
		r.res.ReadFailures++
		r.failStreak++
		s.Logger.WarnContext(ctx, "syncer: read failed; left in backlog", "hirify_id", it.HirifyID, "err", err)
		if r.failStreak >= DefaultMaxFailures {
			return hirify.Vacancy{}, false, fmt.Errorf("%d consecutive read failures, last %d: %w", r.failStreak, it.HirifyID, err)
		}
		return hirify.Vacancy{}, false, nil
	}
	r.failStreak = 0
	if q.Known && !q.Charged { // same-day repeat: free
		if rerr := budget.HirifyRefund(ctx, s.Pool, budget.ActionRead); rerr != nil {
			s.Logger.WarnContext(ctx, "syncer: refund read", "err", rerr)
		}
	} else {
		r.res.ReadsUsed++
	}
	if q.Exhausted() {
		s.Logger.WarnContext(ctx, "syncer: hirify reports no opens left today", "limit", q.Limit, "used", q.Used)
		r.exhausted = true
	}
	return v, true, nil
}

// finish writes counters/status to sync_runs and kv syncer.last_run (even if ctx is cancelled).
func (r *run) finish(ctx context.Context) error {
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	res := r.res
	var errText *string
	if res.Error != "" {
		errText = &res.Error
	}
	_, err := r.s.Pool.Exec(fctx, `UPDATE sync_runs SET finished_at = now(), pages = $2, cards_seen = $3,
		new_vacancies = $4, reads_used = $5, status = $6, error = $7 WHERE id = $1`,
		res.RunID, res.Pages, res.CardsSeen, res.NewVacancies, res.ReadsUsed, res.Status, errText)
	if err != nil {
		return fmt.Errorf("syncer: finish run: %w", err)
	}
	b, _ := json.Marshal(res)
	_, err = r.s.Pool.Exec(fctx, `INSERT INTO kv (key, value, updated_at) VALUES ($1, $2, now())
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`, KVLastRun, b)
	if err != nil {
		return fmt.Errorf("syncer: store last run: %w", err)
	}
	return nil
}
