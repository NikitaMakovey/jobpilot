package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"jobpilot/internal/budget"
	"jobpilot/internal/events"
	"jobpilot/internal/hirify"
)

// HandleCallback processes an inline button press. Callbacks from other chats are denied.
func (s *Service) HandleCallback(ctx context.Context, cb Callback) error {
	if cb.ChatID != s.cfg.ChatID {
		s.log.Warn("sender: callback from foreign chat denied", "chat_id", cb.ChatID, "from_id", cb.FromID)
		return s.msg.AnswerCallback(ctx, cb.ID, "⛔ Нет доступа")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	action, id, ok := parseCallback(cb.Data)
	if !ok {
		return s.msg.AnswerCallback(ctx, cb.ID, "Неизвестная кнопка")
	}
	var (
		answer string
		err    error
	)
	switch action {
	case "prep":
		answer, err = s.onPrepare(ctx, id)
	case "defer":
		answer, err = s.onDefer(ctx, id)
	case "ref":
		answer, err = s.onRefine(ctx, id, cb.MessageID)
	case "rcan":
		answer, err = s.onRefineCancel(ctx, id, cb.MessageID)
	case "rref":
		answer, err = s.onRefineRetry(ctx, id)
	case "acc":
		return s.onAccept(ctx, cb, id) // answers the callback itself before the slow part
	case "noop":
		answer = "Уже в работе ⏳"
	default:
		answer = "Неизвестная кнопка"
	}
	if err != nil {
		answer = "⚠️ Ошибка, попробуйте ещё раз"
	}
	if aerr := s.msg.AnswerCallback(ctx, cb.ID, answer); aerr != nil {
		s.log.Warn("sender: answer callback", "err", aerr)
	}
	return err
}

// lockVacancy loads (status, title) with a row lock.
func lockVacancy(ctx context.Context, tx pgx.Tx, vacancyID int64) (status, title string, found bool, err error) {
	err = tx.QueryRow(ctx, `SELECT status, title FROM vacancies WHERE id = $1 FOR UPDATE`, vacancyID).Scan(&status, &title)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	return status, title, err == nil, err
}

// onPrepare: [📝 Подготовить резюме] (also the retry after a failure and "prepare anyway" after defer).
func (s *Service) onPrepare(ctx context.Context, vacancyID int64) (string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	status, _, found, err := lockVacancy(ctx, tx, vacancyID)
	if err != nil || !found {
		return "Вакансия не найдена", err
	}
	switch status {
	case StatusPreparing:
		return "Уже готовлю ⏳", nil
	case StatusCVReview:
		return "Резюме уже на проверке — см. сообщение с PDF", nil
	case StatusAccepted:
		return "Уже принято ✅", nil
	case StatusSent, StatusApproved, StatusDeferred, StatusCVFailed:
	default:
		return "Сейчас нельзя (статус " + status + ")", nil
	}
	card, err := s.cardMessageID(ctx, tx, vacancyID)
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE vacancies SET status = 'preparing' WHERE id = $1`, vacancyID); err != nil {
		return "", err
	}
	// A pending "why defer?" question is moot once the user decides to prepare.
	if _, err := tx.Exec(ctx, `UPDATE pending_inputs SET resolved_at = now()
		WHERE vacancy_id = $1 AND kind = 'defer_reason' AND resolved_at IS NULL`, vacancyID); err != nil {
		return "", err
	}
	var prior int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM events WHERE dedup_key LIKE $1`,
		fmt.Sprintf("cvreq:%d:%%", vacancyID)).Scan(&prior); err != nil {
		return "", err
	}
	key := fmt.Sprintf("cvreq:%d:v1", vacancyID)
	if prior > 0 {
		key = fmt.Sprintf("cvreq:%d:v1:retry%d", vacancyID, prior)
	}
	evID, err := events.Publish(ctx, tx, events.TopicCVRequested, events.CVRequested{
		VacancyID: vacancyID, ChatID: s.cfg.ChatID, ReplyTo: card,
	}, key)
	if err != nil {
		return "", err
	}
	if evID == 0 { // duplicate key: nothing would run, so do not move to 'preparing'
		return "", fmt.Errorf("sender: cv.requested %s already exists", key)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	s.editMarkup(ctx, card, preparingKeyboard())
	if _, err := s.sendVac(ctx, vacancyID, KindInfo, 0, Message{Text: "⏳ Готовлю резюме…"}); err != nil {
		s.log.Warn("sender: notify preparing", "vacancy_id", vacancyID, "err", err)
	}
	return "Готовлю резюме", nil
}

// onDefer: [⏸ Отложить] → status deferred, deferrals row, ForceReply "why?".
func (s *Service) onDefer(ctx context.Context, vacancyID int64) (string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	status, title, found, err := lockVacancy(ctx, tx, vacancyID)
	if err != nil || !found {
		return "Вакансия не найдена", err
	}
	switch status {
	case StatusDeferred:
		return "Уже отложено", nil
	case StatusSent, StatusApproved, StatusCVFailed:
	default:
		return "Сейчас нельзя (статус " + status + ")", nil
	}
	if _, err := tx.Exec(ctx, `UPDATE vacancies SET status = 'deferred' WHERE id = $1`, vacancyID); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO deferrals (vacancy_id) VALUES ($1)`, vacancyID); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	card, err := s.cardMessageID(ctx, s.pool, vacancyID)
	if err != nil {
		return "", err
	}
	s.editMarkup(ctx, card, deferredKeyboard(vacancyID))
	prompt, err := s.sendVac(ctx, vacancyID, KindDeferPrompt, 0, Message{
		Text:        fmt.Sprintf("Почему откладываем «%s»?", esc(truncRunes(title, 300))),
		ForceReply:  true,
		Placeholder: "Причина…",
	})
	if err != nil {
		return "", err
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO pending_inputs (chat_id, kind, vacancy_id, prompt_message_id)
		VALUES ($1, 'defer_reason', $2, $3)`, s.cfg.ChatID, vacancyID, prompt); err != nil {
		return "", err
	}
	return "Отложено ⏸", nil
}

// onRefine: [✏️ Доработать] → ForceReply "what to fix?" under the CV message. While the
// question is open the CV keeps [✅ Принять] [↩️ Отмена]; its buttons change only after the
// question and its pending_inputs row exist, so a failure never strands the version.
func (s *Service) onRefine(ctx context.Context, cvVersionID, pressedMsg int64) (string, error) {
	var (
		vacancyID int64
		version   int
		status    string
	)
	err := s.pool.QueryRow(ctx, `SELECT vacancy_id, version, status FROM cv_versions WHERE id = $1`, cvVersionID).
		Scan(&vacancyID, &version, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "Резюме не найдено", nil
	}
	if err != nil {
		return "", err
	}
	if status != "review" {
		return "Устарело", nil
	}
	if vs, _, found, err := vacancyStatus(ctx, s.pool, vacancyID); err != nil || !found {
		return "Вакансия не найдена", err
	} else if vs == StatusPreparing {
		return "Уже дорабатываю ⏳", nil
	}
	var open bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pending_inputs
		WHERE chat_id = $1 AND kind = 'refine_feedback' AND cv_version_id = $2 AND resolved_at IS NULL)`,
		s.cfg.ChatID, cvVersionID).Scan(&open); err != nil {
		return "", err
	}
	if open {
		return "Жду комментарий ответом на вопрос ↑", nil
	}
	cvMsg, err := s.cvMessageID(ctx, cvVersionID)
	if err != nil {
		return "", err
	}
	if cvMsg == 0 {
		cvMsg = pressedMsg
	}
	prompt, err := s.sendVac(ctx, vacancyID, KindRefinePrompt, cvVersionID, Message{
		Text:        fmt.Sprintf("Что поправить в резюме v%d? Ответьте на это сообщение (передумали — «↩️ Отмена» под резюме).", version),
		ReplyTo:     cvMsg,
		ForceReply:  true,
		Placeholder: "Что изменить…",
	})
	if err != nil {
		return "", err
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO pending_inputs (chat_id, kind, vacancy_id, cv_version_id, prompt_message_id)
		VALUES ($1, 'refine_feedback', $2, $3, $4)`, s.cfg.ChatID, vacancyID, cvVersionID, prompt); err != nil {
		return "", err
	}
	s.editMarkup(ctx, cvMsg, refiningKeyboard(cvVersionID))
	return "Напишите, что поправить", nil
}

// onRefineCancel: [↩️ Отмена] → close the open "what to fix?" question and restore
// [Принять] [Доработать]. Also repairs a CV message whose buttons were lost.
func (s *Service) onRefineCancel(ctx context.Context, cvVersionID, pressedMsg int64) (string, error) {
	var (
		vacancyID int64
		status    string
	)
	err := s.pool.QueryRow(ctx, `SELECT vacancy_id, status FROM cv_versions WHERE id = $1`, cvVersionID).Scan(&vacancyID, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "Резюме не найдено", nil
	}
	if err != nil {
		return "", err
	}
	if status != "review" {
		return "Устарело", nil
	}
	if vs, _, _, err := vacancyStatus(ctx, s.pool, vacancyID); err != nil {
		return "", err
	} else if vs == StatusPreparing {
		return "Правки уже отправлены — дождитесь новой версии", nil
	}
	tag, err := s.pool.Exec(ctx, `UPDATE pending_inputs SET resolved_at = now()
		WHERE chat_id = $1 AND kind = 'refine_feedback' AND cv_version_id = $2 AND resolved_at IS NULL`, s.cfg.ChatID, cvVersionID)
	if err != nil {
		return "", err
	}
	cvMsg, err := s.cvMessageID(ctx, cvVersionID)
	if err != nil {
		return "", err
	}
	if cvMsg == 0 {
		cvMsg = pressedMsg
	}
	s.editMarkup(ctx, cvMsg, cvKeyboard(cvVersionID))
	if tag.RowsAffected() == 0 {
		return "Кнопки восстановлены", nil
	}
	return "Доработка отменена", nil
}

// onRefineRetry: [🔁 Повторить правки] after a failed refinement → publish the same request
// (same base version and feedback) again, under a new dedup key.
func (s *Service) onRefineRetry(ctx context.Context, requestEventID int64) (string, error) {
	var (
		topic   string
		payload []byte
	)
	err := s.pool.QueryRow(ctx, `SELECT topic, payload FROM events WHERE id = $1`, requestEventID).Scan(&topic, &payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return "Запрос не найден", nil
	}
	if err != nil {
		return "", err
	}
	var req events.CVRequested
	if topic != events.TopicCVRequested || json.Unmarshal(payload, &req) != nil || req.BaseVersionID == 0 || strings.TrimSpace(req.Feedback) == "" {
		return "Неизвестный запрос", nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	status, _, found, err := lockVacancy(ctx, tx, req.VacancyID)
	if err != nil || !found {
		return "Вакансия не найдена", err
	}
	switch status {
	case StatusPreparing:
		return "Уже дорабатываю ⏳", nil
	case StatusAccepted:
		return "Уже принято ✅", nil
	case StatusCVReview, StatusCVFailed:
	default:
		return "Сейчас нельзя (статус " + status + ")", nil
	}
	var (
		baseStatus string
		version    int
	)
	err = tx.QueryRow(ctx, `SELECT status, version FROM cv_versions WHERE id = $1`, req.BaseVersionID).Scan(&baseStatus, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return "Устарело", nil
	}
	if err != nil {
		return "", err
	}
	if baseStatus != "review" {
		return "Устарело", nil
	}
	var prior int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM events WHERE dedup_key LIKE $1`,
		fmt.Sprintf("cvref-retry:%d:%%", requestEventID)).Scan(&prior); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE vacancies SET status = 'preparing' WHERE id = $1`, req.VacancyID); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE pending_inputs SET resolved_at = now()
		WHERE kind = 'refine_feedback' AND cv_version_id = $1 AND resolved_at IS NULL`, req.BaseVersionID); err != nil {
		return "", err
	}
	key := fmt.Sprintf("cvref-retry:%d:%d", requestEventID, prior+1)
	evID, err := events.Publish(ctx, tx, events.TopicCVRequested, req, key)
	if err != nil {
		return "", err
	}
	if evID == 0 {
		return "", fmt.Errorf("sender: cv.requested %s already exists", key)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	if cvMsg, err := s.cvMessageID(ctx, req.BaseVersionID); err == nil {
		s.editMarkup(ctx, cvMsg, nil)
	}
	if _, err := s.sendVac(ctx, req.VacancyID, KindInfo, 0, Message{Text: fmt.Sprintf("🔧 Повторяю доработку резюме v%d…", version)}); err != nil {
		s.log.Warn("sender: notify refining", "vacancy_id", req.VacancyID, "err", err)
	}
	return "Повторяю доработку", nil
}

// vacancyStatus reads a vacancy's status and title without locking.
func vacancyStatus(ctx context.Context, q events.Querier, vacancyID int64) (status, title string, found bool, err error) {
	err = q.QueryRow(ctx, `SELECT status, title FROM vacancies WHERE id = $1`, vacancyID).Scan(&status, &title)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	return status, title, err == nil, err
}

// onAccept: [✅ Принять] → accept in one tx, reveal contacts, send the final message + PDF.
func (s *Service) onAccept(ctx context.Context, cb Callback, cvVersionID int64) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		_ = s.msg.AnswerCallback(ctx, cb.ID, "⚠️ Ошибка, попробуйте ещё раз")
		return err
	}
	defer tx.Rollback(ctx)
	var vacancyID int64
	err = tx.QueryRow(ctx, `UPDATE cv_versions SET status = 'accepted'
		WHERE id = $1 AND status = 'review' RETURNING vacancy_id`, cvVersionID).Scan(&vacancyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.msg.AnswerCallback(ctx, cb.ID, "Устарело")
	}
	if err == nil {
		_, err = tx.Exec(ctx, `UPDATE cv_versions SET status = 'superseded'
			WHERE vacancy_id = $1 AND status = 'review' AND id <> $2`, vacancyID, cvVersionID)
	}
	if err == nil {
		_, err = tx.Exec(ctx, `UPDATE vacancies SET status = 'accepted' WHERE id = $1`, vacancyID)
	}
	if err == nil {
		_, err = tx.Exec(ctx, `INSERT INTO apply_queue (vacancy_id, cv_version_id) VALUES ($1, $2)
			ON CONFLICT (vacancy_id) DO UPDATE SET cv_version_id = EXCLUDED.cv_version_id,
				status = 'todo', accepted_at = now(), applied_at = NULL`, vacancyID, cvVersionID)
	}
	if err == nil {
		_, err = tx.Exec(ctx, `UPDATE pending_inputs SET resolved_at = now()
			WHERE vacancy_id = $1 AND resolved_at IS NULL`, vacancyID)
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		_ = s.msg.AnswerCallback(ctx, cb.ID, "⚠️ Ошибка, попробуйте ещё раз")
		return err
	}
	if aerr := s.msg.AnswerCallback(ctx, cb.ID, "✅ Принято"); aerr != nil {
		s.log.Warn("sender: answer callback", "err", aerr)
	}
	cvMsg, err := s.cvMessageID(ctx, cvVersionID)
	if err != nil {
		s.log.Warn("sender: cv message lookup", "cv_version_id", cvVersionID, "err", err)
	}
	if cvMsg == 0 {
		cvMsg = cb.MessageID
	}
	s.editMarkup(ctx, cvMsg, nil)
	if err := s.deliverAccepted(ctx, vacancyID); err != nil {
		// The acceptance is committed; tell the user how to get the summary instead of leaving
		// only the toast. /reveal re-sends it (contacts are never revealed twice).
		if ferr := s.sendText(ctx, cvMsg, fmt.Sprintf(
			"⚠️ Принято, но не удалось отправить итог (ссылка на PDF и контакты). Повторите: /reveal %d", vacancyID)); ferr != nil {
			s.log.Error("sender: accepted fallback notice", "vacancy_id", vacancyID, "err", ferr)
		}
		return err
	}
	return nil
}

// ensureContacts reveals contacts once (vacancies.contacts NULL) within the daily budget.
// Returns the contacts (nil if unavailable) and a human reason when unavailable.
func (s *Service) ensureContacts(ctx context.Context, vacancyID int64) (json.RawMessage, string, error) {
	var (
		hirifyID int64
		contacts []byte
	)
	if err := s.pool.QueryRow(ctx, `SELECT hirify_id, contacts FROM vacancies WHERE id = $1`, vacancyID).
		Scan(&hirifyID, &contacts); err != nil {
		return nil, "", err
	}
	if contacts != nil {
		return contacts, "", nil
	}
	if s.rev == nil {
		return nil, "Hirify API не настроен (HIRIFY_KEY)", nil
	}
	ok, err := budget.HirifyTake(ctx, s.pool, budget.ActionReveal, s.cfg.DailyRevealBudget)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, fmt.Sprintf("дневной лимит раскрытий исчерпан (%d)", s.cfg.DailyRevealBudget), nil
	}
	raw, err := s.rev.Reveal(ctx, hirifyID)
	if err != nil {
		// Unknown outcome / exhausted: Hirify may have counted it; otherwise give the unit back.
		if !errors.Is(err, hirify.ErrOutcomeUnknown) && !errors.Is(err, hirify.ErrQuotaExhausted) {
			if rerr := budget.HirifyRefund(ctx, s.pool, budget.ActionReveal); rerr != nil {
				s.log.Warn("sender: refund reveal", "err", rerr)
			}
		}
		s.log.Warn("sender: reveal failed", "vacancy_id", vacancyID, "hirify_id", hirifyID, "err", err)
		reason := "ошибка Hirify"
		switch {
		case errors.Is(err, hirify.ErrQuotaExhausted):
			reason = "лимит раскрытий Hirify на сегодня исчерпан"
		case errors.Is(err, hirify.ErrOutcomeUnknown):
			reason = "Hirify не ответил (повтор безопасен)"
		case errors.Is(err, hirify.ErrNotFound):
			reason = "вакансия не найдена на Hirify"
		}
		return nil, reason, nil
	}
	if len(raw) == 0 {
		raw = json.RawMessage("null")
	}
	if _, err := s.pool.Exec(ctx, `UPDATE vacancies SET contacts = $2::jsonb, revealed_at = now() WHERE id = $1`,
		vacancyID, string(raw)); err != nil {
		return raw, "", err
	}
	return raw, "", nil
}

// deliverAccepted sends the "accepted" summary (links, contacts) and the PDF again, under the card.
func (s *Service) deliverAccepted(ctx context.Context, vacancyID int64) error {
	var (
		title          string
		company, url   *string
		canApply       bool
		cvID           int64
		version        int
		pdfPath, token string
	)
	err := s.pool.QueryRow(ctx, `
		SELECT v.title, v.company, v.url, v.can_apply_directly, cv.id, cv.version, cv.pdf_path, cv.public_token
		FROM apply_queue q JOIN vacancies v ON v.id = q.vacancy_id JOIN cv_versions cv ON cv.id = q.cv_version_id
		WHERE q.vacancy_id = $1`, vacancyID).
		Scan(&title, &company, &url, &canApply, &cvID, &version, &pdfPath, &token)
	if err != nil {
		return fmt.Errorf("sender: load accepted %d: %w", vacancyID, err)
	}
	contacts, reason, err := s.ensureContacts(ctx, vacancyID)
	if err != nil {
		s.log.Error("sender: contacts", "vacancy_id", vacancyID, "err", err)
		reason = "внутренняя ошибка"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "🎉 <b>Принято: %s</b>\n", esc(truncRunes(title, 300)))
	if c := deref(company); c != "" {
		b.WriteString("🏢 " + esc(c) + "\n")
	}
	if u := deref(url); u != "" {
		b.WriteString(`🔗 <a href="` + esc(u) + `">Вакансия на Hirify</a>` + "\n")
	}
	if link := publicCVURL(s.cfg.PublicBaseURL, token, s.cvFilename(pdfPath)); link != "" {
		fmt.Fprintf(&b, "📄 <a href=\"%s\">Резюме v%d (PDF)</a>\n", esc(link), version)
	} else {
		fmt.Fprintf(&b, "📄 Резюме v%d — публичная ссылка недоступна (PUBLIC_BASE_URL не задан)\n", version)
	}
	if canApply {
		b.WriteString("✉️ Можно откликнуться прямо на Hirify\n")
	}
	b.WriteString("\n📇 <b>Контакты</b>\n")
	if formatted := formatContacts(contacts); formatted != "" {
		b.WriteString(formatted + "\n")
	} else {
		if reason == "" {
			reason = "Hirify не вернул контактов"
		}
		fmt.Fprintf(&b, "Контакты недоступны: %s.\nПовторить: /reveal %d\n", esc(reason), vacancyID)
	}
	fmt.Fprintf(&b, "\nПосле отклика: /applied %d", vacancyID)

	card, err := s.cardMessageID(ctx, s.pool, vacancyID)
	if err != nil {
		return err
	}
	for _, chunk := range splitMessage(b.String(), MaxMessageRunes) {
		if _, err := s.sendVac(ctx, vacancyID, KindAccepted, cvID, Message{Text: chunk, ReplyTo: card, DisablePreview: true}); err != nil {
			return err
		}
	}
	id, err := s.msg.SendDocument(ctx, Document{
		ChatID:   s.cfg.ChatID,
		Path:     s.pdfPath(pdfPath),
		Filename: s.cvFilename(pdfPath),
		Caption:  fmt.Sprintf("📎 Резюме v%d — «%s»", version, esc(truncRunes(title, 300))),
		ReplyTo:  card,
	})
	if err != nil {
		return err
	}
	return s.record(ctx, vacancyID, KindAccepted, cvID, id)
}

// --- text replies ---------------------------------------------------------------

type pendingInput struct {
	ID, VacancyID, CVVersionID, PromptID int64
	Kind                                 string
	Resolved                             bool
	Title                                string
}

const pendingCols = `p.id, p.vacancy_id, COALESCE(p.cv_version_id, 0), p.prompt_message_id, p.kind, p.resolved_at IS NOT NULL, v.title`

func scanPending(rows pgx.Rows) ([]pendingInput, error) {
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (pendingInput, error) {
		var p pendingInput
		err := r.Scan(&p.ID, &p.VacancyID, &p.CVVersionID, &p.PromptID, &p.Kind, &p.Resolved, &p.Title)
		return p, err
	})
}

func (s *Service) pendingByPrompt(ctx context.Context, promptID int64) ([]pendingInput, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+pendingCols+` FROM pending_inputs p JOIN vacancies v ON v.id = p.vacancy_id
		WHERE p.chat_id = $1 AND p.prompt_message_id = $2 ORDER BY p.id DESC LIMIT 1`, s.cfg.ChatID, promptID)
	if err != nil {
		return nil, err
	}
	return scanPending(rows)
}

// openPending lists unresolved inputs, optionally for one vacancy (vacancyID 0 = all).
func (s *Service) openPending(ctx context.Context, vacancyID int64) ([]pendingInput, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+pendingCols+` FROM pending_inputs p JOIN vacancies v ON v.id = p.vacancy_id
		WHERE p.chat_id = $1 AND p.resolved_at IS NULL AND ($2::bigint = 0 OR p.vacancy_id = $2::bigint) ORDER BY p.id`, s.cfg.ChatID, vacancyID)
	if err != nil {
		return nil, err
	}
	return scanPending(rows)
}

// HandleMessage processes a text message: commands, or answers to open questions.
// Messages from other chats are ignored.
func (s *Service) HandleMessage(ctx context.Context, in Incoming) error {
	if in.ChatID != s.cfg.ChatID {
		s.log.Warn("sender: message from foreign chat ignored", "chat_id", in.ChatID, "from_id", in.FromID)
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if cmd, args, ok := parseCommand(in.Text); ok {
		return s.handleCommand(ctx, in, cmd, args)
	}
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return s.sendText(ctx, in.MessageID, "Я понимаю только текст. Ответьте реплаем на вопрос или используйте кнопки.")
	}

	if in.ReplyTo != 0 {
		ps, err := s.pendingByPrompt(ctx, in.ReplyTo)
		if err != nil {
			return err
		}
		if len(ps) == 1 {
			return s.resolve(ctx, ps[0], text)
		}
		// A reply to some other message of a vacancy (card, CV, info): use that vacancy's open question.
		var vacancyID int64
		err = s.pool.QueryRow(ctx, `SELECT vacancy_id FROM tg_messages WHERE chat_id = $1 AND message_id = $2`,
			s.cfg.ChatID, in.ReplyTo).Scan(&vacancyID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if vacancyID != 0 {
			open, err := s.openPending(ctx, vacancyID)
			if err != nil {
				return err
			}
			switch len(open) {
			case 1:
				return s.resolve(ctx, open[0], text)
			case 0:
				_, err := s.sendVac(ctx, vacancyID, KindInfo, 0, Message{
					Text: "По этой вакансии нет открытого вопроса — используйте кнопки под сообщениями."})
				return err
			default:
				return s.askToPick(ctx, in.MessageID, open)
			}
		}
		// Reply to an unknown message: fall through to the global rule.
	}
	open, err := s.openPending(ctx, 0)
	if err != nil {
		return err
	}
	switch len(open) {
	case 1:
		return s.resolve(ctx, open[0], text)
	case 0:
		return s.sendText(ctx, in.MessageID, "Нет открытых вопросов. Используйте кнопки под вакансиями или /start для справки.")
	default:
		return s.askToPick(ctx, in.MessageID, open)
	}
}

func (s *Service) askToPick(ctx context.Context, replyTo int64, open []pendingInput) error {
	var b strings.Builder
	b.WriteString("Открыто несколько вопросов — ответьте <b>реплаем</b> на нужный:\n")
	for _, p := range open {
		what := "причина отложить"
		if p.Kind == "refine_feedback" {
			what = "правки резюме"
		}
		fmt.Fprintf(&b, "• #%d «%s» — %s\n", p.VacancyID, esc(truncRunes(p.Title, 120)), what)
	}
	return s.sendText(ctx, replyTo, b.String())
}

// resolve applies the user's answer to one open question.
func (s *Service) resolve(ctx context.Context, p pendingInput, text string) error {
	text = truncRunes(text, 3000)
	switch p.Kind {
	case "defer_reason":
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `UPDATE pending_inputs SET resolved_at = now() WHERE id = $1 AND resolved_at IS NULL`, p.ID); err != nil {
			return err
		}
		// Re-answering an already resolved prompt simply updates the reason.
		if _, err := tx.Exec(ctx, `UPDATE deferrals SET reason = $2
			WHERE id = (SELECT max(id) FROM deferrals WHERE vacancy_id = $1)`, p.VacancyID, text); err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		_, err = s.sendVac(ctx, p.VacancyID, KindInfo, 0, Message{Text: "✍️ Записал причину: <i>" + esc(truncRunes(text, 500)) + "</i>"})
		return err

	case "refine_feedback":
		if p.Resolved {
			_, err := s.sendVac(ctx, p.VacancyID, KindInfo, 0, Message{
				Text: "Комментарий к этой версии уже принят — дождитесь новой версии и нажмите «✏️ Доработать» под ней."})
			return err
		}
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		tag, err := tx.Exec(ctx, `UPDATE pending_inputs SET resolved_at = now() WHERE id = $1 AND resolved_at IS NULL`, p.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		var (
			version int
			status  string
		)
		if err := tx.QueryRow(ctx, `SELECT version, status FROM cv_versions WHERE id = $1`, p.CVVersionID).Scan(&version, &status); err != nil {
			return err
		}
		if status != "review" {
			if err := tx.Commit(ctx); err != nil {
				return err
			}
			_, err := s.sendVac(ctx, p.VacancyID, KindInfo, 0, Message{Text: fmt.Sprintf("Резюме v%d уже неактуально — правки не отправлены.", version)})
			return err
		}
		card, err := s.cardMessageID(ctx, tx, p.VacancyID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE vacancies SET status = 'preparing' WHERE id = $1`, p.VacancyID); err != nil {
			return err
		}
		// One key per question: a version can be refined again after a failed refinement.
		key := fmt.Sprintf("cvref:%d:%d", p.CVVersionID, p.ID)
		evID, err := events.Publish(ctx, tx, events.TopicCVRequested, events.CVRequested{
			VacancyID: p.VacancyID, BaseVersionID: p.CVVersionID, Feedback: text, ChatID: s.cfg.ChatID, ReplyTo: card,
		}, key)
		if err != nil {
			return err
		}
		if evID == 0 { // nothing would run: roll back rather than strand the vacancy in 'preparing'
			return fmt.Errorf("sender: cv.requested %s already exists", key)
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		// The feedback is on its way: the old version's buttons go until the result is known
		// (a failure restores them).
		if cvMsg, err := s.cvMessageID(ctx, p.CVVersionID); err == nil {
			s.editMarkup(ctx, cvMsg, nil)
		}
		_, err = s.sendVac(ctx, p.VacancyID, KindInfo, 0, Message{Text: fmt.Sprintf("🔧 Дорабатываю резюме v%d…", version)})
		return err
	}
	return fmt.Errorf("sender: unknown pending input kind %q", p.Kind)
}
