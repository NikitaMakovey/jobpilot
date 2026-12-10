// Package matching scores synced vacancies against the candidate's master CV with Claude.
//
// It consumes events.TopicVacanciesSynced. For each vacancy still in status 'detailed' it asks
// Claude (structured tool output) for a score and a short Russian overview, then in ONE
// transaction upserts matches, moves the vacancy to approved|rejected and, when approved,
// publishes events.TopicMatchApproved (dedup "match:<vacancy_id>"). Vacancies in any other
// status are skipped, so redelivered events are idempotent.
package matching

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jobpilot/internal/claude"
	"jobpilot/internal/events"
	"jobpilot/internal/hirify"
)

// Vacancy statuses touched by the matcher.
const (
	StatusDetailed    = "detailed"
	StatusApproved    = "approved"
	StatusRejected    = "rejected"
	StatusMatchFailed = "match_failed" // Claude kept failing on this vacancy (refusal / bad output)
)

// Purpose recorded in ai_usage.
const Purpose = "match"

// Defaults.
const (
	DefaultThreshold   = 60
	DefaultConcurrency = 4
	DefaultMaxTokens   = 8000
	DefaultGiveUpAfter = 3
)

// LLM is the part of *claude.Client the matcher needs (faked in tests).
type LLM interface {
	Structured(ctx context.Context, r claude.Request, out any) (claude.Usage, error)
}

// Matcher scores vacancies. Zero-valued optional fields take the defaults.
type Matcher struct {
	Pool        *pgxpool.Pool
	LLM         LLM
	System      []claude.SystemBlock // from LoadSystem (cached instructions + profile + master CV + goals)
	Model       string               // MATCH_MODEL
	Effort      string               // optional output_config.effort (e.g. "low")
	Threshold   int                  // MATCH_THRESHOLD (default 60)
	Concurrency int                  // MATCH_CONCURRENCY (default 4)
	MaxTokens   int                  // default 8000
	// GiveUpAfter: on content errors (refusal, no tool call, bad/truncated output) the delivery
	// is retried; from this event attempt on, the vacancy is marked match_failed instead.
	GiveUpAfter int
	Logger      *slog.Logger
}

// Outcome of one vacancy.
type Outcome struct {
	VacancyID int64
	Skipped   bool // not in status 'detailed' (already handled) or missing
	Failed    bool // marked match_failed
	MatchID   int64
	Score     int
	Approved  bool
	Published bool // match.approved event inserted (false on dedup no-op)
}

func (m *Matcher) threshold() int {
	if m.Threshold <= 0 {
		return DefaultThreshold
	}
	return m.Threshold
}

func (m *Matcher) logger() *slog.Logger {
	if m.Logger == nil {
		return slog.Default()
	}
	return m.Logger
}

// isContentError: Claude answered but the answer is unusable; retrying may or may not help.
func isContentError(err error) bool {
	return errors.Is(err, claude.ErrRefusal) || errors.Is(err, claude.ErrNoToolUse) ||
		errors.Is(err, claude.ErrBadOutput) || errors.Is(err, claude.ErrTruncated)
}

// Handle is the events.Handler for events.TopicVacanciesSynced.
func (m *Matcher) Handle(ctx context.Context, ev events.Event) error {
	var p events.VacanciesSynced
	if err := ev.Decode(&p); err != nil {
		return err
	}
	_, err := m.Process(ctx, p.VacancyIDs, ev.Attempt)
	return err
}

// Process scores the given vacancies with bounded concurrency. attempt is the 1-based delivery
// attempt (used for GiveUpAfter). It returns the outcomes of the vacancies that finished and a
// joined error for the ones that must be retried. On claude.ErrBudgetExceeded it stops starting
// new vacancies and returns an error wrapping it.
func (m *Matcher) Process(ctx context.Context, ids []int64, attempt int) ([]Outcome, error) {
	conc := m.Concurrency
	if conc <= 0 {
		conc = DefaultConcurrency
	}
	ids = dedupIDs(ids)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu       sync.Mutex
		outcomes []Outcome
		errs     []error
		wg       sync.WaitGroup
		sem      = make(chan struct{}, conc)
	)
loop:
	for _, id := range ids {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break loop
		}
		if ctx.Err() != nil {
			<-sem
			break
		}
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			defer func() { <-sem }()
			out, err := m.matchOne(ctx, id, attempt)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if errors.Is(err, claude.ErrBudgetExceeded) {
					cancel() // don't start more calls; the budget is a hard stop
				}
				errs = append(errs, fmt.Errorf("vacancy %d: %w", id, err))
				return
			}
			outcomes = append(outcomes, out)
		}(id)
	}
	wg.Wait()
	if len(errs) == 0 && ctx.Err() != nil {
		// Parent ctx cancelled before all ids were started.
		errs = append(errs, ctx.Err())
	}
	return outcomes, errors.Join(errs...)
}

func dedupIDs(ids []int64) []int64 {
	seen := make(map[int64]bool, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// MatchVacancy scores one vacancy (exported for manual re-runs; attempt 1).
func (m *Matcher) MatchVacancy(ctx context.Context, id int64) (Outcome, error) {
	return m.matchOne(ctx, id, 1)
}

func (m *Matcher) matchOne(ctx context.Context, id int64, attempt int) (Outcome, error) {
	log := m.logger().With("vacancy_id", id)
	in, status, err := m.load(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		log.WarnContext(ctx, "matcher: vacancy not found; skipping")
		return Outcome{VacancyID: id, Skipped: true}, nil
	}
	if err != nil {
		return Outcome{}, err
	}
	if status != StatusDetailed {
		log.DebugContext(ctx, "matcher: vacancy not in status detailed; skipping", "status", status)
		return Outcome{VacancyID: id, Skipped: true}, nil
	}

	maxTokens := m.MaxTokens
	if maxTokens <= 0 {
		maxTokens = DefaultMaxTokens
	}
	var res Result
	usage, err := m.LLM.Structured(ctx, claude.Request{
		Model:           m.Model,
		Purpose:         Purpose,
		VacancyID:       id,
		System:          m.System,
		User:            BuildUser(in),
		ToolName:        ToolName,
		ToolDescription: "Submit the fit assessment of this vacancy for the candidate.",
		Schema:          Schema(),
		MaxTokens:       maxTokens,
		Effort:          m.Effort,
	}, &res)
	if err != nil {
		switch {
		case errors.Is(err, claude.ErrBudgetExceeded):
			log.ErrorContext(ctx, "matcher: AI BUDGET EXCEEDED - matching is paused; raise AI_BUDGET_USD and retry dead deliveries", "err", err)
			return Outcome{}, err
		case isContentError(err) && attempt >= m.giveUpAfter():
			log.ErrorContext(ctx, "matcher: giving up on vacancy after repeated Claude failures", "err", err, "attempt", attempt)
			if ferr := m.markFailed(ctx, id); ferr != nil {
				return Outcome{}, ferr
			}
			return Outcome{VacancyID: id, Failed: true}, nil
		default:
			log.WarnContext(ctx, "matcher: claude call failed", "err", err, "attempt", attempt)
			return Outcome{}, err
		}
	}
	res.normalize()
	out, err := m.save(ctx, id, res)
	if err != nil {
		return Outcome{}, err
	}
	log.InfoContext(ctx, "matcher: scored", "score", out.Score, "approved", out.Approved,
		"skipped", out.Skipped, "published", out.Published, "cost_usd", usage.CostUSD)
	return out, nil
}

func (m *Matcher) giveUpAfter() int {
	if m.GiveUpAfter <= 0 {
		return DefaultGiveUpAfter
	}
	return m.GiveUpAfter
}

// load reads the vacancy. Details (full hirify read) override the compact card.
func (m *Matcher) load(ctx context.Context, id int64) (VacancyInput, string, error) {
	var (
		in                 VacancyInput
		status             string
		company, url, desc *string
		card, details      []byte
	)
	err := m.Pool.QueryRow(ctx, `
		SELECT status, title, company, url, card, details, description
		FROM vacancies WHERE id = $1`, id).
		Scan(&status, &in.Title, &company, &url, &card, &details, &desc)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return in, "", err
		}
		return in, "", fmt.Errorf("matcher: load vacancy %d: %w", id, err)
	}
	in.ID = id
	in.Company = deref(company)
	in.URL = deref(url)
	var v hirify.Vacancy
	if len(card) > 0 {
		_ = json.Unmarshal(card, &v) // best effort: card fields share names with the full read
	}
	if len(details) > 0 && string(details) != "null" {
		if err := json.Unmarshal(details, &v); err != nil {
			m.logger().WarnContext(ctx, "matcher: details do not parse; using card", "vacancy_id", id, "err", err)
		}
	}
	if v.Description == "" {
		v.Description = deref(desc)
	}
	in.V = v
	return in, status, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// save writes the match, the vacancy status and (if approved) the event in one transaction.
// If the vacancy left status 'detailed' meanwhile (a concurrent worker), nothing is written.
func (m *Matcher) save(ctx context.Context, id int64, r Result) (Outcome, error) {
	out := Outcome{VacancyID: id, Score: r.Score, Approved: r.Approved(m.threshold())}
	status := StatusRejected
	if out.Approved {
		status = StatusApproved
	}
	jsonList := func(l []string) string {
		b, _ := json.Marshal(l)
		return string(b)
	}

	tx, err := m.Pool.Begin(ctx)
	if err != nil {
		return Outcome{}, fmt.Errorf("matcher: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	tag, err := tx.Exec(ctx, `UPDATE vacancies SET status = $2 WHERE id = $1 AND status = $3`, id, status, StatusDetailed)
	if err != nil {
		return Outcome{}, fmt.Errorf("matcher: update vacancy %d: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return Outcome{VacancyID: id, Skipped: true}, nil
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO matches (vacancy_id, score, approved, verdict, summary, pros, cons, nuances, dealbreakers, model)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7::jsonb, $8::jsonb, $9::jsonb, $10)
		ON CONFLICT (vacancy_id) DO UPDATE SET
			score = EXCLUDED.score, approved = EXCLUDED.approved, verdict = EXCLUDED.verdict,
			summary = EXCLUDED.summary, pros = EXCLUDED.pros, cons = EXCLUDED.cons,
			nuances = EXCLUDED.nuances, dealbreakers = EXCLUDED.dealbreakers,
			model = EXCLUDED.model, created_at = now()
		RETURNING id`,
		id, r.Score, out.Approved, r.Verdict, r.Summary,
		jsonList(r.Pros), jsonList(r.Cons), jsonList(r.Nuances), jsonList(r.Dealbreakers), m.Model,
	).Scan(&out.MatchID)
	if err != nil {
		return Outcome{}, fmt.Errorf("matcher: upsert match %d: %w", id, err)
	}
	if out.Approved {
		evID, err := events.Publish(ctx, tx, events.TopicMatchApproved, events.MatchApproved{
			MatchID: out.MatchID, VacancyID: id, Score: r.Score,
		}, fmt.Sprintf("match:%d", id))
		if err != nil {
			return Outcome{}, fmt.Errorf("matcher: publish match.approved %d: %w", id, err)
		}
		out.Published = evID != 0
	}
	if err := tx.Commit(ctx); err != nil {
		return Outcome{}, fmt.Errorf("matcher: commit %d: %w", id, err)
	}
	return out, nil
}

func (m *Matcher) markFailed(ctx context.Context, id int64) error {
	_, err := m.Pool.Exec(ctx, `UPDATE vacancies SET status = $2 WHERE id = $1 AND status = $3`,
		id, StatusMatchFailed, StatusDetailed)
	if err != nil {
		return fmt.Errorf("matcher: mark vacancy %d failed: %w", id, err)
	}
	return nil
}
