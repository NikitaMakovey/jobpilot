package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jobpilot/internal/events"
)

// Vacancy statuses written by the sender (see migrations/0001_init.sql lifecycle).
const (
	StatusApproved  = "approved"
	StatusSent      = "sent"
	StatusDeferred  = "deferred"
	StatusPreparing = "preparing"
	StatusCVReview  = "cv_review"
	StatusCVFailed  = "cv_failed" // cv-editor gave up; the user can retry from the failure message
	StatusAccepted  = "accepted"
)

// tg_messages kinds.
const (
	KindCard         = "card"
	KindDeferPrompt  = "defer_prompt"
	KindCV           = "cv"
	KindRefinePrompt = "refine_prompt"
	KindAccepted     = "accepted"
	KindInfo         = "info"
)

// Config is the sender's slice of config.Config.
type Config struct {
	ChatID            int64          // the only chat served
	PublicBaseURL     string         // for public CV links
	StorageDir        string         // cv_versions.pdf_path is relative to this
	Location          *time.Location // USER_TIMEZONE for dates shown to the user; nil = UTC
	AIBudgetUSD       float64
	MatchThreshold    int
	DailyReadBudget   int
	DailyRevealBudget int
}

// Revealer reveals a vacancy's contacts (hirify.Client satisfies it).
type Revealer interface {
	Reveal(ctx context.Context, hirifyVacancyID int64) (json.RawMessage, error)
}

// Service holds the sender logic; it is transport-independent (see Messenger).
type Service struct {
	pool *pgxpool.Pool
	msg  Messenger
	rev  Revealer
	cfg  Config
	log  *slog.Logger

	// mu serializes all handlers: one user, low volume, and it rules out
	// double-click races between async bot handlers and the event consumer.
	mu sync.Mutex
}

// New builds the service. rev may be nil (contacts are then reported unavailable).
func New(pool *pgxpool.Pool, msg Messenger, rev Revealer, cfg Config, log *slog.Logger) *Service {
	cfg.Location = zoneOrUTC(cfg.Location)
	if cfg.MatchThreshold <= 0 {
		cfg.MatchThreshold = 60
	}
	if log == nil {
		log = slog.Default()
	}
	return &Service{pool: pool, msg: msg, rev: rev, cfg: cfg, log: log}
}

// HandleEvent is the events.Handler for the sender consumer.
func (s *Service) HandleEvent(ctx context.Context, ev events.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch ev.Topic {
	case events.TopicMatchApproved:
		var p events.MatchApproved
		if err := ev.Decode(&p); err != nil {
			return err
		}
		return s.onMatchApproved(ctx, p)
	case events.TopicCVReady:
		var p events.CVReady
		if err := ev.Decode(&p); err != nil {
			return err
		}
		return s.onCVReady(ctx, p)
	case events.TopicCVFailed:
		var p events.CVFailed
		if err := ev.Decode(&p); err != nil {
			return err
		}
		return s.onCVFailed(ctx, p)
	}
	return events.Permanent(fmt.Errorf("sender: unexpected topic %q", ev.Topic))
}

// HandleUpdate is the go-telegram default handler body.
func (s *Service) HandleUpdate(ctx context.Context, u *models.Update) {
	cb, in := FromUpdate(u)
	var err error
	switch {
	case cb != nil:
		err = s.HandleCallback(ctx, *cb)
	case in != nil:
		err = s.HandleMessage(ctx, *in)
	}
	if err != nil {
		s.log.Error("sender: update failed", "update_id", u.ID, "err", err)
	}
}

// --- shared helpers -------------------------------------------------------------

func (s *Service) pdfPath(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(s.cfg.StorageDir, p)
}

// cardMessageID returns the message id of the vacancy's card (0 if none).
func (s *Service) cardMessageID(ctx context.Context, q events.Querier, vacancyID int64) (int64, error) {
	var id int64
	err := q.QueryRow(ctx, `SELECT message_id FROM tg_messages
		WHERE chat_id = $1 AND vacancy_id = $2 AND kind = 'card' ORDER BY id LIMIT 1`,
		s.cfg.ChatID, vacancyID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

func (s *Service) record(ctx context.Context, vacancyID int64, kind string, cvVersionID, messageID int64) error {
	var cv any
	if cvVersionID != 0 {
		cv = cvVersionID
	}
	// The message is already in Telegram: a lost row would make a redelivery send it again (a
	// duplicate card/CV with live buttons), so retry briefly on a context that survives shutdown.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	var err error
	for attempt := range recordAttempts {
		if attempt > 0 {
			select {
			case <-rctx.Done():
				return fmt.Errorf("sender: record tg_message: %w", errors.Join(err, rctx.Err()))
			case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
			}
		}
		_, err = s.pool.Exec(rctx, `INSERT INTO tg_messages (chat_id, message_id, vacancy_id, cv_version_id, kind)
			VALUES ($1, $2, $3, $4, $5) ON CONFLICT (chat_id, message_id) DO NOTHING`,
			s.cfg.ChatID, messageID, vacancyID, cv, kind)
		if err == nil {
			return nil
		}
		s.log.Warn("sender: record tg_message failed", "attempt", attempt+1, "message_id", messageID, "err", err)
	}
	return fmt.Errorf("sender: record tg_message: %w", err)
}

const recordAttempts = 4

// cvMessageID returns the message id of a CV version's PDF message (0 if none recorded).
func (s *Service) cvMessageID(ctx context.Context, cvVersionID int64) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx, `SELECT message_id FROM tg_messages
		WHERE chat_id = $1 AND cv_version_id = $2 AND kind = 'cv' ORDER BY id LIMIT 1`, s.cfg.ChatID, cvVersionID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// sendVac sends a message about a vacancy, threaded under its card (unless m.ReplyTo is
// set), and records it in tg_messages so replies to it map back to the vacancy.
func (s *Service) sendVac(ctx context.Context, vacancyID int64, kind string, cvVersionID int64, m Message) (int64, error) {
	m.ChatID = s.cfg.ChatID
	if m.ReplyTo == 0 {
		card, err := s.cardMessageID(ctx, s.pool, vacancyID)
		if err != nil {
			return 0, err
		}
		m.ReplyTo = card
	}
	id, err := s.msg.SendMessage(ctx, m)
	if err != nil {
		return 0, err
	}
	return id, s.record(ctx, vacancyID, kind, cvVersionID, id)
}

// sendText sends a non-vacancy message (commands), split to fit Telegram limits.
func (s *Service) sendText(ctx context.Context, replyTo int64, text string) error {
	for i, chunk := range splitMessage(text, MaxMessageRunes) {
		m := Message{ChatID: s.cfg.ChatID, Text: chunk, DisablePreview: true}
		if i == 0 {
			m.ReplyTo = replyTo
		}
		if _, err := s.msg.SendMessage(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) editMarkup(ctx context.Context, messageID int64, kb Keyboard) {
	if messageID == 0 {
		return
	}
	if err := s.msg.EditMarkup(ctx, s.cfg.ChatID, messageID, kb); err != nil {
		s.log.Warn("sender: edit markup", "message_id", messageID, "err", err)
	}
}

func cardKeyboard(vacancyID int64) Keyboard {
	return Keyboard{{
		{Text: "📝 Подготовить резюме", Data: fmt.Sprintf("prep:%d", vacancyID)},
		{Text: "⏸ Отложить", Data: fmt.Sprintf("defer:%d", vacancyID)},
	}}
}

func deferredKeyboard(vacancyID int64) Keyboard {
	return Keyboard{{{Text: "📝 Всё же подготовить резюме", Data: fmt.Sprintf("prep:%d", vacancyID)}}}
}

func preparingKeyboard() Keyboard {
	return Keyboard{{{Text: "⏳ Готовлю резюме…", Data: "noop"}}}
}

// failedKeyboard is the card's keyboard after a first CV failed: retry or defer.
func failedKeyboard(vacancyID int64) Keyboard {
	return Keyboard{{
		{Text: "🔁 Повторить", Data: fmt.Sprintf("prep:%d", vacancyID)},
		{Text: "⏸ Отложить", Data: fmt.Sprintf("defer:%d", vacancyID)},
	}}
}

// refiningKeyboard replaces the CV buttons while the "what to fix?" question is open: the
// version can still be accepted, or the refinement cancelled.
func refiningKeyboard(cvVersionID int64) Keyboard {
	return Keyboard{{
		{Text: "✅ Принять", Data: fmt.Sprintf("acc:%d", cvVersionID)},
		{Text: "↩️ Отмена", Data: fmt.Sprintf("rcan:%d", cvVersionID)},
	}}
}

func cvKeyboard(cvVersionID int64) Keyboard {
	return Keyboard{{
		{Text: "✅ Принять", Data: fmt.Sprintf("acc:%d", cvVersionID)},
		{Text: "✏️ Доработать", Data: fmt.Sprintf("ref:%d", cvVersionID)},
	}}
}

func jsonStrings(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	if json.Unmarshal(raw, &out) == nil {
		return out
	}
	var anys []any
	if json.Unmarshal(raw, &anys) != nil {
		return nil
	}
	for _, a := range anys {
		switch x := a.(type) {
		case string:
			out = append(out, x)
		case nil:
		default:
			b, _ := json.Marshal(x)
			out = append(out, string(b))
		}
	}
	return out
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
