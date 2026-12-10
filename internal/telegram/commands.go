package telegram

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"jobpilot/internal/budget"
	"jobpilot/internal/events"
)

// SyncRequestedKey is the kv key /sync upserts; the syncer polls it and runs a manual sync.
const SyncRequestedKey = "sync_requested"

var statusRU = map[string]string{
	"pending_details": "ждут деталей",
	"detailed":        "получены детали",
	"scored":          "оценены",
	"rejected":        "отклонены AI",
	"approved":        "одобрены AI",
	"sent":            "отправлены в чат",
	"deferred":        "отложены",
	"preparing":       "готовится резюме",
	"cv_review":       "резюме на проверке",
	"cv_failed":       "ошибка резюме",
	"accepted":        "приняты",
}

const helpText = `🤖 <b>jobpilot</b> — личный конвейер поиска работы.

Новые подходящие вакансии (матч ≥ порога) приходят карточками с кнопками:
• <b>📝 Подготовить резюме</b> — AI соберёт одностраничное резюме под вакансию и пришлёт PDF;
• <b>⏸ Отложить</b> — спрошу причину (ответьте <b>реплаем</b> на вопрос).

Под PDF: <b>✅ Принять</b> (раскрою контакты, дам публичную ссылку на резюме, вакансия уйдёт в очередь на отклик) или <b>✏️ Доработать</b> (напишите, что поправить, реплаем; передумали — <b>↩️ Отмена</b>). Если доработка не удалась, предыдущая версия остаётся доступной.

Команды:
/stats — статистика конвейера
/queue — очередь на отклик
/deferred — отложенные (последние 20)
/sync — запросить синхронизацию сейчас
/budget — расход AI и лимиты Hirify
/applied &lt;id&gt; — отметить, что откликнулся
/reveal &lt;id&gt; — повторить получение контактов`

func (s *Service) handleCommand(ctx context.Context, in Incoming, cmd, args string) error {
	switch cmd {
	case "start", "help":
		return s.sendText(ctx, 0, helpText)
	case "stats":
		return s.cmdStats(ctx)
	case "queue":
		return s.cmdQueue(ctx)
	case "deferred":
		return s.cmdDeferred(ctx)
	case "sync":
		return s.cmdSync(ctx, in.MessageID)
	case "budget":
		return s.cmdBudget(ctx)
	case "applied":
		return s.cmdApplied(ctx, in.MessageID, args)
	case "reveal":
		return s.cmdReveal(ctx, in.MessageID, args)
	}
	return s.sendText(ctx, in.MessageID, "Неизвестная команда. /start — справка.")
}

func parseID(args string) (int64, bool) {
	f := strings.Fields(strings.TrimPrefix(strings.TrimSpace(args), "#"))
	if len(f) == 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(f[0], "#"), 10, 64)
	return n, err == nil && n > 0
}

func (s *Service) cmdStats(ctx context.Context) error {
	var b strings.Builder
	b.WriteString("📊 <b>Статистика</b>\n\n<b>Вакансии по статусам</b>\n")
	rows, err := s.pool.Query(ctx, `SELECT status, count(*) FROM vacancies GROUP BY status ORDER BY count(*) DESC`)
	if err != nil {
		return err
	}
	total := 0
	type sc struct {
		status string
		n      int
	}
	counts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (sc, error) {
		var x sc
		return x, r.Scan(&x.status, &x.n)
	})
	if err != nil {
		return err
	}
	for _, c := range counts {
		label := statusRU[c.status]
		if label == "" {
			label = c.status
		}
		fmt.Fprintf(&b, "• %s: %d\n", esc(label), c.n)
		total += c.n
	}
	fmt.Fprintf(&b, "Всего: %d\n", total)

	var matches, approved int
	if err := s.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE approved) FROM matches`).Scan(&matches, &approved); err != nil {
		return err
	}
	fmt.Fprintf(&b, "\n🎯 Оценено AI: %d, одобрено (≥%d%%): %d\n", matches, s.cfg.MatchThreshold, approved)

	var todo, applied int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 'todo'), count(*) FILTER (WHERE status = 'applied') FROM apply_queue`).Scan(&todo, &applied); err != nil {
		return err
	}
	fmt.Fprintf(&b, "📬 Очередь на отклик: %d, откликнулся: %d\n", todo, applied)

	if err := s.writeSpend(ctx, &b, false); err != nil {
		return err
	}

	st, err := events.Stats(ctx, s.pool)
	if err != nil {
		return err
	}
	b.WriteString("\n<b>Очередь событий</b>\n")
	for _, c := range st {
		fmt.Fprintf(&b, "• %s: ждут %d, повтор %d, в работе %d, ошибки %d\n",
			esc(c.Consumer), c.Pending, c.Retrying, c.Processing, c.Dead)
	}
	return s.sendText(ctx, 0, b.String())
}

// writeSpend appends AI spend and Hirify usage; detailed adds the per-purpose breakdown.
func (s *Service) writeSpend(ctx context.Context, b *strings.Builder, detailed bool) error {
	l := budget.Ledger{Pool: s.pool, LimitUSD: s.cfg.AIBudgetUSD}
	spent, err := l.Spent(ctx)
	if err != nil {
		return err
	}
	today, err := l.SpentToday(ctx)
	if err != nil {
		return err
	}
	pct := 0.0
	if s.cfg.AIBudgetUSD > 0 {
		pct = spent / s.cfg.AIBudgetUSD * 100
	}
	fmt.Fprintf(b, "\n💸 <b>AI</b>: %s из %s (%.0f%%), сегодня %s\n", money(spent), money(s.cfg.AIBudgetUSD), pct, money(today))
	if detailed {
		rows, err := s.pool.Query(ctx, `SELECT purpose, model, count(*), COALESCE(sum(cost_usd), 0)::float8
			FROM ai_usage GROUP BY purpose, model ORDER BY 4 DESC`)
		if err != nil {
			return err
		}
		type pu struct {
			purpose, model string
			n              int
			cost           float64
		}
		list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pu, error) {
			var x pu
			return x, r.Scan(&x.purpose, &x.model, &x.n, &x.cost)
		})
		if err != nil {
			return err
		}
		for _, x := range list {
			fmt.Fprintf(b, "• %s (%s): %d вызовов, %s\n", esc(x.purpose), esc(x.model), x.n, money(x.cost))
		}
		if s.cfg.AIBudgetUSD > 0 {
			fmt.Fprintf(b, "Остаток: %s\n", money(s.cfg.AIBudgetUSD-spent))
		}
	}
	reads, err := budget.HirifyUsedToday(ctx, s.pool, budget.ActionRead)
	if err != nil {
		return err
	}
	reveals, err := budget.HirifyUsedToday(ctx, s.pool, budget.ActionReveal)
	if err != nil {
		return err
	}
	fmt.Fprintf(b, "🔎 <b>Hirify сегодня (UTC)</b>: чтений %d/%d, раскрытий контактов %d/%d\n",
		reads, s.cfg.DailyReadBudget, reveals, s.cfg.DailyRevealBudget)
	return nil
}

func (s *Service) cmdBudget(ctx context.Context) error {
	var b strings.Builder
	b.WriteString("💰 <b>Бюджет</b>\n")
	if err := s.writeSpend(ctx, &b, true); err != nil {
		return err
	}
	return s.sendText(ctx, 0, b.String())
}

func (s *Service) cmdQueue(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `
		SELECT v.id, v.title, COALESCE(v.company, ''), COALESCE(v.url, ''), v.contacts, cv.version, cv.public_token, cv.pdf_path, q.accepted_at
		FROM apply_queue q JOIN vacancies v ON v.id = q.vacancy_id JOIN cv_versions cv ON cv.id = q.cv_version_id
		WHERE q.status = 'todo' ORDER BY q.accepted_at`)
	if err != nil {
		return err
	}
	type item struct {
		id             int64
		title, company string
		url            string
		contacts       []byte
		version        int
		token          string
		pdfPath        string
		acceptedAt     time.Time
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (item, error) {
		var x item
		return x, r.Scan(&x.id, &x.title, &x.company, &x.url, &x.contacts, &x.version, &x.token, &x.pdfPath, &x.acceptedAt)
	})
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return s.sendText(ctx, 0, "📬 Очередь на отклик пуста.")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "📬 <b>Очередь на отклик</b> (%d)\n", len(items))
	for _, x := range items {
		fmt.Fprintf(&b, "\n<b>#%d %s</b>", x.id, esc(truncRunes(x.title, 150)))
		if x.company != "" {
			b.WriteString(" — " + esc(truncRunes(x.company, 80)))
		}
		b.WriteString("\n")
		var links []string
		if x.url != "" {
			links = append(links, `<a href="`+esc(x.url)+`">Hirify</a>`)
		}
		if link := publicCVURL(s.cfg.PublicBaseURL, x.token, s.cvFilename(x.pdfPath)); link != "" {
			links = append(links, fmt.Sprintf(`<a href="%s">CV v%d</a>`, esc(link), x.version))
		}
		if len(links) > 0 {
			b.WriteString(strings.Join(links, " · ") + "\n")
		}
		if c := formatContacts(x.contacts); c != "" {
			lines := strings.Split(c, "\n")
			if len(lines) > 4 {
				lines = append(lines[:4], "• …")
			}
			b.WriteString(strings.Join(lines, "\n") + "\n")
		} else {
			fmt.Fprintf(&b, "контакты: нет — /reveal %d\n", x.id)
		}
		fmt.Fprintf(&b, "/applied %d\n", x.id)
	}
	return s.sendText(ctx, 0, b.String())
}

func (s *Service) cmdDeferred(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `
		SELECT v.id, v.title, COALESCE(v.company, ''), d.reason, d.created_at
		FROM (SELECT DISTINCT ON (vacancy_id) * FROM deferrals ORDER BY vacancy_id, created_at DESC, id DESC) d
		JOIN vacancies v ON v.id = d.vacancy_id
		WHERE v.status = 'deferred' -- only vacancies still deferred (not prepared/accepted later)
		ORDER BY d.created_at DESC, d.id DESC LIMIT 20`)
	if err != nil {
		return err
	}
	type item struct {
		id             int64
		title, company string
		reason         *string
		at             time.Time
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (item, error) {
		var x item
		return x, r.Scan(&x.id, &x.title, &x.company, &x.reason, &x.at)
	})
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return s.sendText(ctx, 0, "⏸ Отложенных вакансий нет.")
	}
	var b strings.Builder
	b.WriteString("⏸ <b>Отложенные</b> (последние 20)\n")
	for _, x := range items {
		fmt.Fprintf(&b, "\n<b>#%d %s</b>", x.id, esc(truncRunes(x.title, 150)))
		if x.company != "" {
			b.WriteString(" — " + esc(truncRunes(x.company, 80)))
		}
		reason := "<i>(без причины)</i>"
		if x.reason != nil && strings.TrimSpace(*x.reason) != "" {
			reason = esc(truncRunes(*x.reason, 300))
		}
		fmt.Fprintf(&b, "\n%s · %s\n", x.at.In(s.cfg.Location).Format("02.01 15:04"), reason)
	}
	return s.sendText(ctx, 0, b.String())
}

func (s *Service) cmdSync(ctx context.Context, replyTo int64) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO kv (key, value, updated_at)
		VALUES ($1, jsonb_build_object('requested_at', now(), 'by', 'telegram'), now())
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`, SyncRequestedKey)
	if err != nil {
		return err
	}
	return s.sendText(ctx, replyTo, "🔄 Синхронизация запрошена — syncer запустит её в ближайшую минуту.")
}

func (s *Service) cmdApplied(ctx context.Context, replyTo int64, args string) error {
	id, ok := parseID(args)
	if !ok {
		return s.sendText(ctx, replyTo, "Использование: /applied &lt;id вакансии&gt; (id есть в /queue)")
	}
	tag, err := s.pool.Exec(ctx, `UPDATE apply_queue SET status = 'applied', applied_at = now()
		WHERE vacancy_id = $1 AND status = 'todo'`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.sendText(ctx, replyTo, fmt.Sprintf("Вакансии #%d нет в очереди (или уже отмечена).", id))
	}
	_, err = s.sendVac(ctx, id, KindInfo, 0, Message{Text: fmt.Sprintf("📮 #%d отмечена как «откликнулся». Удачи!", id)})
	return err
}

func (s *Service) cmdReveal(ctx context.Context, replyTo int64, args string) error {
	id, ok := parseID(args)
	if !ok {
		return s.sendText(ctx, replyTo, "Использование: /reveal &lt;id вакансии&gt;")
	}
	var inQueue bool
	err := s.pool.QueryRow(ctx, `SELECT true FROM apply_queue WHERE vacancy_id = $1`, id).Scan(&inQueue)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.sendText(ctx, replyTo, fmt.Sprintf("Вакансия #%d не принята — контакты раскрываются только после «✅ Принять».", id))
	}
	if err != nil {
		return err
	}
	return s.deliverAccepted(ctx, id)
}
