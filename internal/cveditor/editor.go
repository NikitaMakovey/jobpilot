// Package cveditor consumes cv.requested events: it asks Claude for a tailored CV (as a
// cvrender.Document), renders and compiles it to a one-page PDF (shortening with Claude if it
// overflows), stores a new cv_versions row and publishes cv.ready, all in one transaction.
// On a final failure it publishes cv.failed so the owner hears about it in Telegram.
package cveditor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jobpilot/internal/claude"
	"jobpilot/internal/cvrender"
	"jobpilot/internal/events"
)

// AI is the Claude client (claude.Client implements it).
type AI interface {
	Structured(ctx context.Context, r claude.Request, out any) (claude.Usage, error)
}

// Builder renders and compiles a Document (cvrender.Builder implements it).
type Builder interface {
	Build(ctx context.Context, doc cvrender.Document) (cvrender.Result, error)
}

// Purposes recorded in ai_usage.
const (
	PurposeGenerate = "cv_generate"
	PurposeRefine   = "cv_refine"
	PurposeShorten  = "cv_shorten"
)

// ToolName is the output tool Claude calls with the Document.
const ToolName = "submit_cv"

// Defaults.
const (
	DefaultMaxShortenRetries = 3
	DefaultMaxAttempts       = 3
	DefaultEffort            = "high"
)

// Service handles cv.requested.
type Service struct {
	Pool    *pgxpool.Pool
	AI      AI
	Builder Builder
	Prompts Prompts
	Model   string // CV_MODEL

	StorageDir        string // PDFs go to StorageDir/cv/<vacancy_id>/v<version>/<Name>_CV.pdf
	MaxShortenRetries int    // CV_MAX_SHORTEN_RETRIES; 0 = default 3, negative = none
	// MaxAttempts must equal the consumer's MaxAttempts: on the last attempt a retryable
	// error is turned into cv.failed instead of being returned (the bus would just dead-letter it).
	MaxAttempts int
	Effort      string // Claude effort for generate/refine (default "high"); shorten uses "medium"
	Logger      *slog.Logger
}

func (s *Service) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func (s *Service) maxAttempts() int {
	if s.MaxAttempts > 0 {
		return s.MaxAttempts
	}
	return DefaultMaxAttempts
}

func (s *Service) shortenRetries() int {
	switch {
	case s.MaxShortenRetries < 0:
		return 0
	case s.MaxShortenRetries == 0:
		return DefaultMaxShortenRetries
	}
	return s.MaxShortenRetries
}

// Handle is the events.Handler for events.ConsumerCVEditor.
func (s *Service) Handle(ctx context.Context, ev events.Event) error {
	var req events.CVRequested
	if err := ev.Decode(&req); err != nil {
		return err
	}
	if req.VacancyID <= 0 {
		return events.Permanent(fmt.Errorf("cveditor: event %d has no vacancy_id", ev.ID))
	}
	log := s.log().With("event_id", ev.ID, "vacancy_id", req.VacancyID, "attempt", ev.Attempt)

	// Redelivery guard: a version created after this request with the same feedback means the
	// request was already served (cv.ready was published in the same transaction).
	if id, ver, ok, err := s.alreadyDone(ctx, ev, req); err != nil {
		return err
	} else if ok {
		log.InfoContext(ctx, "cveditor: request already served, skipping", "cv_version_id", id, "version", ver)
		return nil
	}

	res, err := s.produce(ctx, log, req)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err() // shutdown: let the bus release the delivery
	}
	if errors.Is(err, errVacancyMissing) {
		log.WarnContext(ctx, "cveditor: vacancy not found")
		return events.Permanent(err)
	}
	if retryable(err) && ev.Attempt < s.maxAttempts() {
		log.WarnContext(ctx, "cveditor: attempt failed, will retry", "err", err)
		return err
	}
	log.ErrorContext(ctx, "cveditor: CV generation failed", "err", err, "pages", res)
	if ferr := s.fail(ctx, ev, req, err); ferr != nil {
		return ferr
	}
	return nil
}

var errVacancyMissing = errors.New("cveditor: vacancy not found")

// retryable: transient failures (network, API overload after SDK retries, DB) are retried by
// the bus. Deterministic or money-related failures are not: a retry would only spend budget.
func retryable(err error) bool {
	switch {
	case errors.Is(err, claude.ErrBudgetExceeded),
		errors.Is(err, claude.ErrRefusal),
		errors.Is(err, claude.ErrNoToolUse),
		errors.Is(err, claude.ErrBadOutput),
		errors.Is(err, claude.ErrTruncated),
		errors.Is(err, cvrender.ErrTooLong),
		cvrender.IsValidationError(err),
		events.IsPermanent(err):
		return false
	}
	var ce *cvrender.CompileError
	return !errors.As(err, &ce)
}

// produce runs the whole pipeline for one request. The int is the last page count (for logs).
func (s *Service) produce(ctx context.Context, log *slog.Logger, req events.CVRequested) (int, error) {
	vac, err := s.loadVacancy(ctx, req.VacancyID)
	if err != nil {
		return 0, err
	}
	match, err := s.loadMatch(ctx, req.VacancyID)
	if err != nil {
		return 0, err
	}
	feedback := strings.TrimSpace(req.Feedback)
	var base *cvrender.Document
	if feedback != "" {
		if base, err = s.loadBase(ctx, req.VacancyID, req.BaseVersionID); err != nil {
			return 0, err
		}
	}

	purpose, user := PurposeGenerate, generateMessage(vac, match, feedback)
	if base != nil {
		purpose, user = PurposeRefine, refineMessage(vac, match, *base, feedback)
	}
	doc, err := s.ask(ctx, req.VacancyID, purpose, user, s.effort())
	if err != nil {
		return 0, err
	}

	var res cvrender.Result
	for shorten := 0; ; shorten++ {
		res, err = s.Builder.Build(ctx, doc)
		var tl *cvrender.TooLongError
		if !errors.As(err, &tl) {
			break
		}
		if shorten >= s.shortenRetries() {
			return tl.Pages, fmt.Errorf("after %d shortening rounds: %w", shorten, err)
		}
		log.InfoContext(ctx, "cveditor: CV too long, shortening", "pages", tl.Pages, "words", doc.WordCount(), "round", shorten+1)
		if doc, err = s.ask(ctx, req.VacancyID, PurposeShorten, shortenMessage(vac, doc, tl.Pages, feedback), "medium"); err != nil {
			return tl.Pages, err
		}
	}
	if err != nil {
		return 0, err
	}
	for _, w := range truthWarnings(doc, s.Prompts.MasterCV) {
		log.WarnContext(ctx, "cveditor: CV fact not found verbatim in master CV", "detail", w)
	}

	id, version, err := s.save(ctx, req, doc, res, feedback)
	if err != nil {
		return res.Pages, err
	}
	log.InfoContext(ctx, "cveditor: CV ready", "cv_version_id", id, "version", version, "pages", res.Pages,
		"font_scale", res.FontScale, "words", doc.WordCount())
	return res.Pages, nil
}

func (s *Service) effort() string {
	if s.Effort != "" {
		return s.Effort
	}
	return DefaultEffort
}

// ask runs one structured Claude call and returns a normalized, validated Document.
func (s *Service) ask(ctx context.Context, vacancyID int64, purpose, user, effort string) (cvrender.Document, error) {
	var doc cvrender.Document
	_, err := s.AI.Structured(ctx, claude.Request{
		Model:           s.Model,
		Purpose:         purpose,
		VacancyID:       vacancyID,
		System:          s.Prompts.systemBlocks(),
		User:            user,
		ToolName:        ToolName,
		ToolDescription: "Submit the complete tailored CV as structured data. Plain text in every field.",
		Schema:          cvrender.Schema(),
		Effort:          effort,
	}, &doc)
	if err != nil {
		return doc, err
	}
	doc.NormalizeContacts()
	if err := doc.Validate(); err != nil {
		return doc, err
	}
	return doc, nil
}

// ---------------------------------------------------------------- persistence

func (s *Service) alreadyDone(ctx context.Context, ev events.Event, req events.CVRequested) (int64, int, bool, error) {
	var fb any
	if f := strings.TrimSpace(req.Feedback); f != "" {
		fb = f
	}
	var id int64
	var ver int
	err := s.Pool.QueryRow(ctx, `
		SELECT id, version FROM cv_versions
		WHERE vacancy_id = $1 AND created_at > $2 AND feedback IS NOT DISTINCT FROM $3::text
		ORDER BY version DESC LIMIT 1`, req.VacancyID, ev.CreatedAt, fb).Scan(&id, &ver)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, fmt.Errorf("cveditor: idempotency check: %w", err)
	}
	return id, ver, true, nil
}

func (s *Service) loadVacancy(ctx context.Context, id int64) (vacancyInfo, error) {
	v := vacancyInfo{ID: id}
	var company, url, desc *string
	var details []byte
	err := s.Pool.QueryRow(ctx, `SELECT title, company, url, description, details FROM vacancies WHERE id = $1`, id).
		Scan(&v.Title, &company, &url, &desc, &details)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, errVacancyMissing
	}
	if err != nil {
		return v, fmt.Errorf("cveditor: load vacancy: %w", err)
	}
	v.Company, v.URL, v.Description = deref(company), deref(url), deref(desc)
	if v.Description == "" && len(details) > 0 {
		var d struct {
			Description string `json:"description"`
		}
		_ = json.Unmarshal(details, &d)
		v.Description = d.Description
	}
	v.Facts = detailFacts(details)
	return v, nil
}

func (s *Service) loadMatch(ctx context.Context, vacancyID int64) (matchInfo, error) {
	var m matchInfo
	var pros, cons, nuances []byte
	err := s.Pool.QueryRow(ctx, `SELECT score, verdict, summary, pros, cons, nuances FROM matches WHERE vacancy_id = $1`, vacancyID).
		Scan(&m.Score, &m.Verdict, &m.Summary, &pros, &cons, &nuances)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, nil
	}
	if err != nil {
		return m, fmt.Errorf("cveditor: load match: %w", err)
	}
	m.Found = true
	m.Pros, m.Cons, m.Nuances = stringList(pros), stringList(cons), stringList(nuances)
	return m, nil
}

// stringList decodes a JSONB list of strings (or of objects, rendered compactly).
func stringList(b []byte) []string {
	var raw []json.RawMessage
	if json.Unmarshal(b, &raw) != nil {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		var s string
		if json.Unmarshal(r, &s) == nil {
			out = append(out, s)
		} else {
			out = append(out, compactJSON(r))
		}
	}
	return out
}

// loadBase returns the version to refine: baseID if given (and belonging to the vacancy),
// else the newest version; nil if the vacancy has none.
func (s *Service) loadBase(ctx context.Context, vacancyID, baseID int64) (*cvrender.Document, error) {
	var content []byte
	var err error
	if baseID > 0 {
		err = s.Pool.QueryRow(ctx, `SELECT content FROM cv_versions WHERE id = $1 AND vacancy_id = $2`, baseID, vacancyID).Scan(&content)
	}
	if baseID <= 0 || errors.Is(err, pgx.ErrNoRows) {
		err = s.Pool.QueryRow(ctx, `SELECT content FROM cv_versions WHERE vacancy_id = $1 ORDER BY version DESC LIMIT 1`, vacancyID).Scan(&content)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cveditor: load base version: %w", err)
	}
	var d cvrender.Document
	if err := json.Unmarshal(content, &d); err != nil {
		return nil, fmt.Errorf("cveditor: decode base version: %w", err)
	}
	return &d, nil
}

// save writes the PDF and, in one transaction, inserts the version, supersedes older review
// versions, moves the vacancy to cv_review and publishes cv.ready.
func (s *Service) save(ctx context.Context, req events.CVRequested, doc cvrender.Document, res cvrender.Result, feedback string) (int64, int, error) {
	content, err := json.Marshal(doc)
	if err != nil {
		return 0, 0, fmt.Errorf("cveditor: encode document: %w", err)
	}
	token, err := newToken()
	if err != nil {
		return 0, 0, err
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("cveditor: begin: %w", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // no-op after commit

	// Lock the vacancy so concurrent requests for it get consecutive versions.
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM vacancies WHERE id = $1 FOR UPDATE`, req.VacancyID).Scan(&status); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, 0, errVacancyMissing
		}
		return 0, 0, fmt.Errorf("cveditor: lock vacancy: %w", err)
	}
	var version int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(version), 0) + 1 FROM cv_versions WHERE vacancy_id = $1`, req.VacancyID).Scan(&version); err != nil {
		return 0, 0, fmt.Errorf("cveditor: next version: %w", err)
	}
	rel := filepath.ToSlash(filepath.Join("cv", strconv.FormatInt(req.VacancyID, 10), "v"+strconv.Itoa(version), doc.FileName()))
	if err := writeFileAtomic(filepath.Join(s.StorageDir, filepath.FromSlash(rel)), res.PDF); err != nil {
		return 0, 0, fmt.Errorf("cveditor: write PDF: %w", err)
	}
	var fb any
	if feedback != "" {
		fb = feedback
	}
	var id int64
	err = tx.QueryRow(ctx, `
		INSERT INTO cv_versions (vacancy_id, version, feedback, content, tex, pdf_path, pages, public_token, model)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING id`,
		req.VacancyID, version, fb, content, res.Tex, rel, res.Pages, token, s.Model).Scan(&id)
	if err != nil {
		return 0, 0, fmt.Errorf("cveditor: insert cv_version: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE cv_versions SET status = 'superseded' WHERE vacancy_id = $1 AND status = 'review' AND id <> $2`, req.VacancyID, id); err != nil {
		return 0, 0, fmt.Errorf("cveditor: supersede: %w", err)
	}
	if status != "accepted" {
		if _, err := tx.Exec(ctx, `UPDATE vacancies SET status = 'cv_review' WHERE id = $1`, req.VacancyID); err != nil {
			return 0, 0, fmt.Errorf("cveditor: vacancy status: %w", err)
		}
	}
	ready := events.CVReady{VacancyID: req.VacancyID, CVVersionID: id, Version: version, ChatID: req.ChatID, ReplyTo: req.ReplyTo}
	if _, err := events.Publish(ctx, tx, events.TopicCVReady, ready, fmt.Sprintf("cv:%d:%d", req.VacancyID, version)); err != nil {
		return 0, 0, fmt.Errorf("cveditor: publish cv.ready: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, fmt.Errorf("cveditor: commit: %w", err)
	}
	return id, version, nil
}

// fail publishes cv.failed and updates the vacancy: back to cv_review when a reviewable version
// still exists (a failed refinement leaves the previous version usable and the sender restores its
// buttons), else cv_failed. An accepted vacancy is left alone.
func (s *Service) fail(ctx context.Context, ev events.Event, req events.CVRequested, cause error) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("cveditor: begin: %w", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	var hasReview bool
	err = tx.QueryRow(ctx, `
		UPDATE vacancies v SET status = CASE WHEN r.has THEN 'cv_review' ELSE 'cv_failed' END
		FROM (SELECT EXISTS (SELECT 1 FROM cv_versions WHERE vacancy_id = $1 AND status = 'review') AS has) r
		WHERE v.id = $1 AND v.status <> 'accepted'
		RETURNING r.has`, req.VacancyID).Scan(&hasReview)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("cveditor: mark failed: %w", err)
	}
	failed := events.CVFailed{VacancyID: req.VacancyID, Error: userMessage(cause, hasReview), ChatID: req.ChatID, ReplyTo: req.ReplyTo}
	if _, err := events.Publish(ctx, tx, events.TopicCVFailed, failed, fmt.Sprintf("cv-failed:%d", ev.ID)); err != nil {
		return fmt.Errorf("cveditor: publish cv.failed: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("cveditor: commit: %w", err)
	}
	return nil
}

// OnDead is the events.Consumer dead-letter hook. A delivery that dies without Handle having
// published cv.failed (the container was killed on the last attempt, so the lease expired) would
// otherwise leave the vacancy in 'preparing' forever; this publishes cv.failed for it. Repeats are
// harmless: cv.failed is deduplicated by event id.
func (s *Service) OnDead(ctx context.Context, ev events.Event, cause error) error {
	var req events.CVRequested
	if err := ev.Decode(&req); err != nil || req.VacancyID <= 0 {
		return nil // undecodable: nothing to report
	}
	if errors.Is(cause, errVacancyMissing) {
		return nil
	}
	if _, _, done, err := s.alreadyDone(ctx, ev, req); err != nil {
		return err
	} else if done {
		return nil
	}
	var exists bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM vacancies WHERE id = $1)`, req.VacancyID).Scan(&exists); err != nil {
		return fmt.Errorf("cveditor: on-dead: %w", err)
	}
	if !exists {
		return nil
	}
	s.log().ErrorContext(ctx, "cveditor: request dead-lettered, reporting failure", "event_id", ev.ID,
		"vacancy_id", req.VacancyID, "cause", cause)
	return s.fail(ctx, ev, req, cause)
}

// userMessage is the Russian text shown in Telegram for a failure. hasReview: an earlier version
// is still reviewable (its «Доработать» button is restored by the sender).
func userMessage(err error, hasReview bool) string {
	var tl *cvrender.TooLongError
	switch {
	case errors.Is(err, claude.ErrBudgetExceeded):
		return "Исчерпан бюджет Claude API (AI_BUDGET_USD). Увеличьте лимит и запросите резюме снова."
	case errors.Is(err, events.ErrLeaseExpired):
		return "Генерация прервалась (сервис cv-editor перезапускался во время работы). Запросите резюме снова."
	case errors.As(err, &tl):
		msg := "Резюме не поместилось на одну страницу даже после сокращений"
		if tl.Pages > 0 {
			msg += fmt.Sprintf(" (%d стр.)", tl.Pages)
		}
		if hasReview {
			return msg + ". Предыдущая версия по-прежнему доступна: нажмите под ней «Доработать» и напишите, что убрать."
		}
		return msg + ". Нажмите «Повторить» — или отложите вакансию."
	case errors.Is(err, claude.ErrRefusal):
		return "Claude отказался генерировать резюме для этой вакансии."
	case errors.Is(err, claude.ErrNoToolUse), errors.Is(err, claude.ErrBadOutput), errors.Is(err, claude.ErrTruncated), cvrender.IsValidationError(err):
		return "Claude вернул некорректное резюме: " + truncate(err.Error(), 300)
	}
	var ce *cvrender.CompileError
	if errors.As(err, &ce) {
		return "Ошибка сборки PDF (LaTeX/tectonic): " + truncate(ce.Err.Error(), 200)
	}
	return "Не удалось подготовить резюме: " + truncate(err.Error(), 300)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("cveditor: token: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*.pdf")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
