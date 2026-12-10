package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"jobpilot/internal/events"
)

// onMatchApproved sends the vacancy card. Idempotent: skipped if a card already exists.
func (s *Service) onMatchApproved(ctx context.Context, p events.MatchApproved) error {
	card, err := s.cardMessageID(ctx, s.pool, p.VacancyID)
	if err != nil {
		return err
	}
	if card != 0 {
		s.log.Info("sender: card already sent", "vacancy_id", p.VacancyID)
		return nil
	}
	var (
		d                         cardData
		company, url              *string
		published                 *time.Time
		details, cardJSON         []byte
		pros, cons, nuances, brks []byte
	)
	err = s.pool.QueryRow(ctx, `
		SELECT v.title, v.company, v.url, v.published_at, v.details, v.card,
		       m.score, m.verdict, m.summary, m.pros, m.cons, m.nuances, m.dealbreakers
		FROM vacancies v JOIN matches m ON m.vacancy_id = v.id
		WHERE v.id = $1`, p.VacancyID).Scan(&d.Title, &company, &url, &published, &details, &cardJSON,
		&d.Score, &d.Verdict, &d.Summary, &pros, &cons, &nuances, &brks)
	if errors.Is(err, pgx.ErrNoRows) {
		return events.Permanent(fmt.Errorf("sender: vacancy %d has no match", p.VacancyID))
	}
	if err != nil {
		return fmt.Errorf("sender: load vacancy %d: %w", p.VacancyID, err)
	}
	d.Company, d.URL, d.PublishedAt = deref(company), deref(url), published
	d.Info = parseInfo(details, cardJSON)
	d.Zone = s.cfg.Location
	d.Pros, d.Cons, d.Nuances, d.Breakers = jsonStrings(pros), jsonStrings(cons), jsonStrings(nuances), jsonStrings(brks)

	id, err := s.msg.SendMessage(ctx, Message{
		ChatID:         s.cfg.ChatID,
		Text:           renderCard(d),
		Keyboard:       cardKeyboard(p.VacancyID),
		DisablePreview: true,
	})
	if err != nil {
		return err
	}
	if err := s.record(ctx, p.VacancyID, KindCard, 0, id); err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `UPDATE vacancies SET status = 'sent'
		WHERE id = $1 AND status IN ('approved', 'scored', 'detailed')`, p.VacancyID)
	return err
}

// onCVReady sends the PDF under the card with [Принять] [Доработать]. Idempotent per cv_version.
func (s *Service) onCVReady(ctx context.Context, p events.CVReady) error {
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tg_messages
		WHERE chat_id = $1 AND cv_version_id = $2 AND kind = 'cv')`, s.cfg.ChatID, p.CVVersionID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		s.log.Info("sender: cv already sent", "cv_version_id", p.CVVersionID)
		return nil
	}
	var (
		vacancyID       int64
		version         int
		pdfPath, status string
		title           string
	)
	err := s.pool.QueryRow(ctx, `SELECT cv.vacancy_id, cv.version, cv.pdf_path, cv.status, v.title
		FROM cv_versions cv JOIN vacancies v ON v.id = cv.vacancy_id WHERE cv.id = $1`, p.CVVersionID).
		Scan(&vacancyID, &version, &pdfPath, &status, &title)
	if errors.Is(err, pgx.ErrNoRows) {
		return events.Permanent(fmt.Errorf("sender: cv_version %d not found", p.CVVersionID))
	}
	if err != nil {
		return err
	}
	if status != "review" {
		s.log.Info("sender: cv not in review, not sending", "cv_version_id", p.CVVersionID, "status", status)
		return nil
	}
	card, err := s.cardMessageID(ctx, s.pool, vacancyID)
	if err != nil {
		return err
	}
	if card == 0 {
		card = p.ReplyTo
	}
	id, err := s.msg.SendDocument(ctx, Document{
		ChatID:   s.cfg.ChatID,
		Path:     s.pdfPath(pdfPath),
		Filename: s.cvFilename(pdfPath),
		Caption:  fmt.Sprintf("📄 Резюме v%d для «%s»", version, esc(truncRunes(title, 300))),
		ReplyTo:  card,
		Keyboard: cvKeyboard(p.CVVersionID),
	})
	if err != nil {
		return err
	}
	if err := s.record(ctx, vacancyID, KindCV, p.CVVersionID, id); err != nil {
		return err
	}
	s.editMarkup(ctx, card, nil) // drop "⏳ Готовлю резюме…"
	_, err = s.pool.Exec(ctx, `UPDATE vacancies SET status = 'cv_review'
		WHERE id = $1 AND status IN ('preparing', 'cv_failed')`, vacancyID)
	return err
}

// onCVFailed tells the user under the card. Two cases:
//   - an earlier version is still in review (a refinement failed): the vacancy goes back to
//     cv_review, that version's [Принять] [Доработать] are restored, and the retry button
//     re-sends the same feedback against the same version;
//   - no reviewable version (the first CV failed): the vacancy is cv_failed and both the card
//     and the failure message offer a retry from scratch.
func (s *Service) onCVFailed(ctx context.Context, p events.CVFailed) error {
	var title string
	err := s.pool.QueryRow(ctx, `SELECT title FROM vacancies WHERE id = $1`, p.VacancyID).Scan(&title)
	if errors.Is(err, pgx.ErrNoRows) {
		return events.Permanent(fmt.Errorf("sender: vacancy %d not found", p.VacancyID))
	}
	if err != nil {
		return err
	}
	var (
		reviewID      int64
		reviewVersion int
	)
	err = s.pool.QueryRow(ctx, `SELECT id, version FROM cv_versions WHERE vacancy_id = $1 AND status = 'review'
		ORDER BY version DESC LIMIT 1`, p.VacancyID).Scan(&reviewID, &reviewVersion)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	card, err := s.cardMessageID(ctx, s.pool, p.VacancyID)
	if err != nil {
		return err
	}
	detail := esc(truncRunes(strings.TrimSpace(p.Error), 800))

	if reviewID == 0 {
		if _, err := s.pool.Exec(ctx, `UPDATE vacancies SET status = 'cv_failed' WHERE id = $1 AND status = 'preparing'`, p.VacancyID); err != nil {
			return err
		}
		s.editMarkup(ctx, card, failedKeyboard(p.VacancyID)) // replace "⏳ Готовлю резюме…"
		_, err := s.sendVac(ctx, p.VacancyID, KindInfo, 0, Message{
			Text:     fmt.Sprintf("❌ Не удалось подготовить резюме для «%s».\n<code>%s</code>", esc(truncRunes(title, 200)), detail),
			Keyboard: Keyboard{{{Text: "🔁 Повторить", Data: fmt.Sprintf("prep:%d", p.VacancyID)}}},
		})
		return err
	}

	// A refinement failed: the previous version stays usable.
	if _, err := s.pool.Exec(ctx, `UPDATE vacancies SET status = 'cv_review' WHERE id = $1 AND status IN ('preparing', 'cv_failed')`, p.VacancyID); err != nil {
		return err
	}
	s.editMarkup(ctx, card, nil)
	cvMsg, err := s.cvMessageID(ctx, reviewID)
	if err != nil {
		return err
	}
	s.editMarkup(ctx, cvMsg, cvKeyboard(reviewID))

	// Offer to re-send the failed feedback if the last request was a refinement of this version.
	var (
		reqID   int64
		payload []byte
		kb      Keyboard
	)
	err = s.pool.QueryRow(ctx, `SELECT id, payload FROM events WHERE topic = $1 AND (payload->>'vacancy_id')::bigint = $2
		ORDER BY id DESC LIMIT 1`, events.TopicCVRequested, p.VacancyID).Scan(&reqID, &payload)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var req events.CVRequested
	if reqID != 0 && json.Unmarshal(payload, &req) == nil && req.BaseVersionID == reviewID && strings.TrimSpace(req.Feedback) != "" {
		kb = Keyboard{{{Text: "🔁 Повторить правки", Data: fmt.Sprintf("rref:%d", reqID)}}}
	}
	where := "под ним снова доступны «Принять» и «Доработать»"
	if cvMsg == 0 {
		where = "его можно принять или доработать"
	}
	_, err = s.sendVac(ctx, p.VacancyID, KindInfo, 0, Message{
		Text: fmt.Sprintf("❌ Не удалось доработать резюме для «%s».\n<code>%s</code>\n\nРезюме v%d по-прежнему актуально — %s.",
			esc(truncRunes(title, 200)), detail, reviewVersion, where),
		Keyboard: kb,
	})
	return err
}
