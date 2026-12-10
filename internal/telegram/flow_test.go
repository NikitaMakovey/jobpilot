package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/jackc/pgx/v5/pgxpool"

	"jobpilot/internal/events"
	"jobpilot/internal/hirify"
	"jobpilot/internal/testpg"
)

const testChat int64 = 555

// --- fakes ---------------------------------------------------------------------

type sentItem struct {
	ID  int64
	Doc bool
	Msg Message
	D   Document
}

func (s sentItem) text() string {
	if s.Doc {
		return s.D.Caption
	}
	return s.Msg.Text
}
func (s sentItem) replyTo() int64 {
	if s.Doc {
		return s.D.ReplyTo
	}
	return s.Msg.ReplyTo
}
func (s sentItem) keyboard() Keyboard {
	if s.Doc {
		return s.D.Keyboard
	}
	return s.Msg.Keyboard
}

type fakeMessenger struct {
	mu      sync.Mutex
	next    int64
	sent    []sentItem
	edits   map[int64]Keyboard
	answers []string
}

func newFake() *fakeMessenger { return &fakeMessenger{next: 100, edits: map[int64]Keyboard{}} }

func (f *fakeMessenger) SendMessage(_ context.Context, m Message) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if runeLen(m.Text) > MaxMessageRunes {
		return 0, fmt.Errorf("Bad Request: message is too long")
	}
	f.next++
	f.sent = append(f.sent, sentItem{ID: f.next, Msg: m})
	return f.next, nil
}

func (f *fakeMessenger) SendDocument(_ context.Context, d Document) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := os.Stat(d.Path); err != nil {
		return 0, err
	}
	f.next++
	f.sent = append(f.sent, sentItem{ID: f.next, Doc: true, D: d})
	return f.next, nil
}

func (f *fakeMessenger) EditMarkup(_ context.Context, _ int64, id int64, kb Keyboard) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.edits[id] = kb
	return nil
}

func (f *fakeMessenger) AnswerCallback(_ context.Context, _ string, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = append(f.answers, text)
	return nil
}

func (f *fakeMessenger) last() sentItem {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent[len(f.sent)-1]
}

func (f *fakeMessenger) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

func (f *fakeMessenger) lastAnswer() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.answers[len(f.answers)-1]
}

func (f *fakeMessenger) since(n int) []sentItem {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sentItem(nil), f.sent[n:]...)
}

type fakeRevealer struct {
	mu    sync.Mutex
	calls []int64
	err   error
	data  string
}

func (r *fakeRevealer) Reveal(_ context.Context, id int64) (json.RawMessage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, id)
	if r.err != nil {
		return nil, r.err
	}
	return json.RawMessage(r.data), nil
}

// --- env -----------------------------------------------------------------------

type env struct {
	t       *testing.T
	ctx     context.Context
	pool    *pgxpool.Pool
	msg     *fakeMessenger
	rev     *fakeRevealer
	svc     *Service
	storage string
	cbN     int
}

func newEnv(t *testing.T, mutate ...func(*Config)) *env {
	t.Helper()
	pool := testpg.New(t)
	e := &env{t: t, ctx: context.Background(), pool: pool, msg: newFake(), storage: t.TempDir(),
		rev: &fakeRevealer{data: `{"contacts":[{"type":"email","value":"hr@acme.io"}],"apply_url":"https://acme.io/apply"}`}}
	cfg := Config{ChatID: testChat, PublicBaseURL: "https://jobs.example.com", StorageDir: e.storage,
		AIBudgetUSD: 90, DailyReadBudget: 800, DailyRevealBudget: 20}
	for _, m := range mutate {
		m(&cfg)
	}
	e.svc = New(pool, e.msg, e.rev, cfg, nil)
	return e
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(e.ctx, sql, args...); err != nil {
		e.t.Fatalf("exec %q: %v", sql, err)
	}
}

func (e *env) seedVacancy(hirifyID int64, title string, score int) int64 {
	e.t.Helper()
	var id int64
	details := `{"remote_type":"global","work_format":["remote"],"english_level":"c1","salary":null}`
	err := e.pool.QueryRow(e.ctx, `INSERT INTO vacancies (idempotency_key, hirify_id, slug, title, company, url, card, details,
		status, published_at) VALUES ($1, $2, $3, $4, 'Acme <Inc>', $5, '{}', $6, 'approved', now()) RETURNING id`,
		fmt.Sprintf("hirify:%d", hirifyID), hirifyID, fmt.Sprintf("%d-slug", hirifyID), title,
		fmt.Sprintf("https://hirify.me/jobs/%d", hirifyID), details).Scan(&id)
	if err != nil {
		e.t.Fatal(err)
	}
	e.exec(`INSERT INTO matches (vacancy_id, score, approved, verdict, summary, pros, cons, nuances, model)
		VALUES ($1, $2, true, 'Хорошо подходит', 'Go + AI', '["Go","LLM"]', '["офис раз в месяц"]', '["уточнить визу"]', 'claude-sonnet-5-5')`, id, score)
	return id
}

func (e *env) seedCV(vacancyID int64, version int) int64 {
	e.t.Helper()
	rel := fmt.Sprintf("cv/%d/v%d/Alex_Example_CV.pdf", vacancyID, version)
	if err := os.MkdirAll(filepath.Join(e.storage, filepath.Dir(rel)), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.storage, rel), []byte("%PDF-1.5 fake"), 0o644); err != nil {
		e.t.Fatal(err)
	}
	var id int64
	err := e.pool.QueryRow(e.ctx, `INSERT INTO cv_versions (vacancy_id, version, content, tex, pdf_path, pages, public_token, model)
		VALUES ($1, $2, '{}', '\documentclass{x}', $3, 1, $4, 'claude-opus-5-5') RETURNING id`,
		vacancyID, version, rel, fmt.Sprintf("tok%d_%d", vacancyID, version)).Scan(&id)
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) event(topic string, payload any) {
	e.t.Helper()
	b, _ := json.Marshal(payload)
	if err := e.svc.HandleEvent(e.ctx, events.Event{ID: 1, Topic: topic, Payload: b, Attempt: 1}); err != nil {
		e.t.Fatalf("event %s: %v", topic, err)
	}
}

func (e *env) press(msgID int64, data string) string {
	e.t.Helper()
	e.cbN++
	if err := e.svc.HandleCallback(e.ctx, Callback{ID: fmt.Sprint(e.cbN), ChatID: testChat, MessageID: msgID, FromID: testChat, Data: data}); err != nil {
		e.t.Fatalf("callback %s: %v", data, err)
	}
	return e.msg.lastAnswer()
}

func (e *env) say(text string, replyTo int64) {
	e.t.Helper()
	if err := e.svc.HandleMessage(e.ctx, Incoming{ChatID: testChat, MessageID: 9000 + int64(e.msg.count()), ReplyTo: replyTo, FromID: testChat, Text: text}); err != nil {
		e.t.Fatalf("message %q: %v", text, err)
	}
}

func (e *env) str(sql string, args ...any) string {
	e.t.Helper()
	var s *string
	if err := e.pool.QueryRow(e.ctx, sql, args...).Scan(&s); err != nil {
		e.t.Fatalf("query %q: %v", sql, err)
	}
	if s == nil {
		return "<nil>"
	}
	return *s
}

func (e *env) num(sql string, args ...any) int64 {
	e.t.Helper()
	var n int64
	if err := e.pool.QueryRow(e.ctx, sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("query %q: %v", sql, err)
	}
	return n
}

func (e *env) status(vacancyID int64) string {
	return e.str(`SELECT status FROM vacancies WHERE id = $1`, vacancyID)
}

func (e *env) card(vacancyID int64) int64 {
	return e.num(`SELECT message_id FROM tg_messages WHERE vacancy_id = $1 AND kind = 'card'`, vacancyID)
}

func (e *env) cvRequests() []events.CVRequested {
	e.t.Helper()
	rows, err := e.pool.Query(e.ctx, `SELECT payload FROM events WHERE topic = $1 ORDER BY id`, events.TopicCVRequested)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []events.CVRequested
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			e.t.Fatal(err)
		}
		var p events.CVRequested
		_ = json.Unmarshal(b, &p)
		out = append(out, p)
	}
	return out
}

func mustContain(t *testing.T, s string, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			t.Errorf("expected %q in:\n%s", sub, s)
		}
	}
}

func eq[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

// --- tests ---------------------------------------------------------------------

func TestFullFlowAndReplyIsolation(t *testing.T) {
	e := newEnv(t)
	a := e.seedVacancy(1001, "Senior Go A", 78)
	b := e.seedVacancy(1002, "Senior Go B", 65)

	// Cards.
	e.event(events.TopicMatchApproved, events.MatchApproved{VacancyID: a, Score: 78})
	e.event(events.TopicMatchApproved, events.MatchApproved{VacancyID: b, Score: 65})
	e.event(events.TopicMatchApproved, events.MatchApproved{VacancyID: a, Score: 78}) // duplicate delivery
	eq(t, "messages after cards", e.msg.count(), 2)
	cardA, cardB := e.card(a), e.card(b)
	first := e.msg.since(0)[0]
	mustContain(t, first.Msg.Text, "🟡 <b>78%</b>", "<b>Senior Go A</b>", "Acme &lt;Inc&gt;", "удалённо · весь мир", "Хорошо подходит", "• Go", "уточнить визу", "https://hirify.me/jobs/1001")
	eq(t, "card buttons", fmt.Sprint(first.Msg.Keyboard), fmt.Sprint(cardKeyboard(a)))
	eq(t, "status a", e.status(a), StatusSent)

	// Defer both; each prompt is a ForceReply under its own card.
	eq(t, "defer answer", e.press(cardA, fmt.Sprintf("defer:%d", a)), "Отложено ⏸")
	promptA := e.msg.last()
	eq(t, "promptA reply_to", promptA.replyTo(), cardA)
	eq(t, "promptA force", promptA.Msg.ForceReply, true)
	mustContain(t, promptA.Msg.Text, "Почему откладываем «Senior Go A»?")
	eq(t, "card A markup", fmt.Sprint(e.msg.edits[cardA]), fmt.Sprint(deferredKeyboard(a)))
	eq(t, "status a", e.status(a), StatusDeferred)
	eq(t, "second defer", e.press(cardA, fmt.Sprintf("defer:%d", a)), "Уже отложено")
	e.press(cardB, fmt.Sprintf("defer:%d", b))
	promptB := e.msg.last()
	eq(t, "promptB reply_to", promptB.replyTo(), cardB)

	// Ambiguous: not a reply, two open questions -> ask to pick, nothing resolved.
	e.say("просто текст", 0)
	mustContain(t, e.msg.last().Msg.Text, "несколько вопросов", "Senior Go A", "Senior Go B")
	eq(t, "open inputs", e.num(`SELECT count(*) FROM pending_inputs WHERE resolved_at IS NULL`), int64(2))

	// Reply to B's prompt touches only B.
	e.say("причина Б", promptB.ID)
	eq(t, "reason b", e.str(`SELECT reason FROM deferrals WHERE vacancy_id = $1`, b), "причина Б")
	eq(t, "reason a", e.str(`SELECT reason FROM deferrals WHERE vacancy_id = $1`, a), "<nil>")
	eq(t, "confirm b reply_to", e.msg.last().replyTo(), cardB)
	mustContain(t, e.msg.last().Msg.Text, "Записал причину")

	// Now exactly one open question: a plain message resolves it.
	e.say("причина А", 0)
	eq(t, "reason a", e.str(`SELECT reason FROM deferrals WHERE vacancy_id = $1`, a), "причина А")
	eq(t, "confirm a reply_to", e.msg.last().replyTo(), cardA)
	e.say("ещё текст", 0)
	mustContain(t, e.msg.last().Msg.Text, "Нет открытых вопросов")

	// Prepare A (from deferred).
	eq(t, "prep answer", e.press(cardA, fmt.Sprintf("prep:%d", a)), "Готовлю резюме")
	eq(t, "status a", e.status(a), StatusPreparing)
	reqs := e.cvRequests()
	if len(reqs) != 1 || reqs[0].VacancyID != a || reqs[0].ReplyTo != cardA || reqs[0].ChatID != testChat || reqs[0].BaseVersionID != 0 {
		t.Fatalf("cv requests = %+v", reqs)
	}
	eq(t, "dedup key", e.str(`SELECT dedup_key FROM events WHERE topic = $1`, events.TopicCVRequested), fmt.Sprintf("cvreq:%d:v1", a))
	eq(t, "card A markup", fmt.Sprint(e.msg.edits[cardA]), fmt.Sprint(preparingKeyboard()))
	eq(t, "preparing reply_to", e.msg.last().replyTo(), cardA)
	eq(t, "double prep", e.press(cardA, fmt.Sprintf("prep:%d", a)), "Уже готовлю ⏳")
	eq(t, "cv requests", len(e.cvRequests()), 1)
	eq(t, "noop", e.press(cardA, "noop"), "Уже в работе ⏳")

	// CV v1 ready.
	cv1 := e.seedCV(a, 1)
	e.event(events.TopicCVReady, events.CVReady{VacancyID: a, CVVersionID: cv1, Version: 1, ChatID: testChat, ReplyTo: cardA})
	doc1 := e.msg.last()
	eq(t, "doc", doc1.Doc, true)
	eq(t, "doc reply_to", doc1.replyTo(), cardA)
	eq(t, "doc path", doc1.D.Path, filepath.Join(e.storage, fmt.Sprintf("cv/%d/v1/Alex_Example_CV.pdf", a)))
	eq(t, "doc filename", doc1.D.Filename, "Alex_Example_CV.pdf")
	mustContain(t, doc1.D.Caption, "Резюме v1 для «Senior Go A»")
	eq(t, "doc buttons", fmt.Sprint(doc1.keyboard()), fmt.Sprint(cvKeyboard(cv1)))
	eq(t, "status a", e.status(a), StatusCVReview)
	n := e.msg.count()
	e.event(events.TopicCVReady, events.CVReady{VacancyID: a, CVVersionID: cv1, Version: 1})
	eq(t, "cv ready idempotent", e.msg.count(), n)

	// Refine: prompt replies to the CV message.
	eq(t, "ref answer", e.press(doc1.ID, fmt.Sprintf("ref:%d", cv1)), "Напишите, что поправить")
	refPrompt := e.msg.last()
	eq(t, "ref prompt reply_to", refPrompt.replyTo(), doc1.ID)
	mustContain(t, refPrompt.Msg.Text, "Что поправить в резюме v1?")
	eq(t, "cv markup while refining", fmt.Sprint(e.msg.edits[doc1.ID]), fmt.Sprint(refiningKeyboard(cv1)))
	eq(t, "double ref", e.press(doc1.ID, fmt.Sprintf("ref:%d", cv1)), "Жду комментарий ответом на вопрос ↑")

	// A reply to B's card must not be used as feedback for A.
	e.say("сделай короче", cardB)
	eq(t, "isolation: cv requests", len(e.cvRequests()), 1)
	eq(t, "isolation reply_to", e.msg.last().replyTo(), cardB)
	mustContain(t, e.msg.last().Msg.Text, "нет открытого вопроса")

	// Reply to the refine prompt.
	e.say("сделай короче", refPrompt.ID)
	reqs = e.cvRequests()
	if len(reqs) != 2 || reqs[1].BaseVersionID != cv1 || reqs[1].Feedback != "сделай короче" || reqs[1].ReplyTo != cardA {
		t.Fatalf("refine request = %+v", reqs)
	}
	pid := e.num(`SELECT id FROM pending_inputs WHERE kind = 'refine_feedback' AND cv_version_id = $1`, cv1)
	eq(t, "refine dedup", e.num(`SELECT count(*) FROM events WHERE dedup_key = $1`, fmt.Sprintf("cvref:%d:%d", cv1, pid)), int64(1))
	eq(t, "cv markup after feedback", len(e.msg.edits[doc1.ID]), 0)
	eq(t, "status a", e.status(a), StatusPreparing)
	mustContain(t, e.msg.last().Msg.Text, "Дорабатываю резюме v1")
	eq(t, "refining reply_to", e.msg.last().replyTo(), cardA)
	e.say("ещё правка", refPrompt.ID) // second reply to the same prompt: no new request
	eq(t, "cv requests", len(e.cvRequests()), 2)

	// v2 arrives (cv-editor supersedes v1).
	cv2 := e.seedCV(a, 2)
	e.exec(`UPDATE cv_versions SET status = 'superseded' WHERE id = $1`, cv1)
	e.event(events.TopicCVReady, events.CVReady{VacancyID: a, CVVersionID: cv2, Version: 2})
	doc2 := e.msg.last()
	mustContain(t, doc2.D.Caption, "Резюме v2")
	eq(t, "stale ref", e.press(doc1.ID, fmt.Sprintf("ref:%d", cv1)), "Устарело")
	eq(t, "stale acc", e.press(doc1.ID, fmt.Sprintf("acc:%d", cv1)), "Устарело")

	// Accept v2.
	before := e.msg.count()
	eq(t, "acc answer", e.press(doc2.ID, fmt.Sprintf("acc:%d", cv2)), "✅ Принято")
	eq(t, "cv2 status", e.str(`SELECT status FROM cv_versions WHERE id = $1`, cv2), "accepted")
	eq(t, "status a", e.status(a), StatusAccepted)
	eq(t, "queue", e.str(`SELECT status FROM apply_queue WHERE vacancy_id = $1 AND cv_version_id = $2`, a, cv2), "todo")
	eq(t, "reveal calls", fmt.Sprint(e.rev.calls), "[1001]")
	eq(t, "contacts stored", e.num(`SELECT count(*) FROM vacancies WHERE id = $1 AND contacts IS NOT NULL AND revealed_at IS NOT NULL`, a), int64(1))
	eq(t, "reveal usage", e.num(`SELECT used FROM hirify_usage WHERE action = 'reveal'`), int64(1))
	out := e.msg.since(before)
	if len(out) != 2 {
		t.Fatalf("accept sent %d messages", len(out))
	}
	mustContain(t, out[0].Msg.Text, "Принято: Senior Go A", `href="mailto:hr@acme.io"`,
		fmt.Sprintf(`href="https://jobs.example.com/cv/tok%d_2/Alex_Example_CV.pdf"`, a), "https://hirify.me/jobs/1001", fmt.Sprintf("/applied %d", a))
	eq(t, "accepted reply_to", out[0].replyTo(), cardA)
	eq(t, "pdf duplicated", out[1].Doc, true)
	eq(t, "pdf reply_to", out[1].replyTo(), cardA)
	eq(t, "accepted tg kinds", e.num(`SELECT count(*) FROM tg_messages WHERE vacancy_id = $1 AND kind = 'accepted'`, a), int64(2))
	eq(t, "double acc", e.press(doc2.ID, fmt.Sprintf("acc:%d", cv2)), "Устарело")

	// /reveal re-sends without another reveal call (contacts already stored).
	e.say(fmt.Sprintf("/reveal %d", a), 0)
	eq(t, "reveal calls", len(e.rev.calls), 1)

	// Every message about A is a reply to A's card (or to A's CV message for the refine prompt).
	for _, s := range e.msg.since(0) {
		var vid int64
		_ = e.pool.QueryRow(e.ctx, `SELECT vacancy_id FROM tg_messages WHERE message_id = $1`, s.ID).Scan(&vid)
		if vid == 0 || s.ID == cardA || s.ID == cardB {
			continue
		}
		want := e.card(vid)
		if s.ID == refPrompt.ID {
			want = doc1.ID
		}
		if s.replyTo() != want {
			t.Errorf("message %d (vacancy %d, %q) replies to %d, want %d", s.ID, vid, s.text(), s.replyTo(), want)
		}
	}

	// Queue + applied.
	e.say("/queue", 0)
	mustContain(t, e.msg.last().Msg.Text, "Senior Go A", "CV v2", "mailto:hr@acme.io")
	e.say(fmt.Sprintf("/applied %d", a), 0)
	eq(t, "applied", e.str(`SELECT status FROM apply_queue WHERE vacancy_id = $1`, a), "applied")
	e.say("/queue", 0)
	mustContain(t, e.msg.last().Msg.Text, "пуста")
}

func TestRevealFailureStillAccepts(t *testing.T) {
	e := newEnv(t)
	a := e.seedVacancy(2001, "Go Dev", 70)
	e.event(events.TopicMatchApproved, events.MatchApproved{VacancyID: a})
	card := e.card(a)
	e.press(card, fmt.Sprintf("prep:%d", a))
	cv := e.seedCV(a, 1)
	e.event(events.TopicCVReady, events.CVReady{VacancyID: a, CVVersionID: cv, Version: 1})

	e.rev.err = fmt.Errorf("%w: reveal: boom", hirify.ErrOutcomeUnknown)
	before := e.msg.count()
	e.press(e.msg.last().ID, fmt.Sprintf("acc:%d", cv))
	eq(t, "status", e.status(a), StatusAccepted)
	eq(t, "queue", e.num(`SELECT count(*) FROM apply_queue WHERE vacancy_id = $1`, a), int64(1))
	out := e.msg.since(before)
	if len(out) != 2 {
		t.Fatalf("sent %d", len(out))
	}
	mustContain(t, out[0].Msg.Text, "Контакты недоступны", fmt.Sprintf("/reveal %d", a))
	eq(t, "not refunded on unknown outcome", e.num(`SELECT used FROM hirify_usage WHERE action = 'reveal'`), int64(1))

	// A rejected request is refunded.
	e.rev.err = fmt.Errorf("%w: gone", hirify.ErrNotFound)
	e.say(fmt.Sprintf("/reveal %d", a), 0)
	eq(t, "refunded", e.num(`SELECT used FROM hirify_usage WHERE action = 'reveal'`), int64(1))

	// Retry succeeds.
	e.rev.err = nil
	e.say(fmt.Sprintf("/reveal %d", a), 0)
	eq(t, "reveal calls", len(e.rev.calls), 3)
	mustContain(t, e.msg.since(0)[e.msg.count()-2].Msg.Text, "mailto:hr@acme.io")

	// /reveal for something not accepted.
	b := e.seedVacancy(2002, "Other", 70)
	e.say(fmt.Sprintf("/reveal %d", b), 0)
	mustContain(t, e.msg.last().Msg.Text, "не принята")
}

func TestRevealBudgetExhausted(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.DailyRevealBudget = 0 })
	a := e.seedVacancy(3001, "Go Dev", 70)
	e.event(events.TopicMatchApproved, events.MatchApproved{VacancyID: a})
	e.press(e.card(a), fmt.Sprintf("prep:%d", a))
	cv := e.seedCV(a, 1)
	e.event(events.TopicCVReady, events.CVReady{VacancyID: a, CVVersionID: cv, Version: 1})
	before := e.msg.count()
	e.press(e.msg.last().ID, fmt.Sprintf("acc:%d", cv))
	mustContain(t, e.msg.since(before)[0].Msg.Text, "лимит раскрытий исчерпан")
	eq(t, "no reveal", len(e.rev.calls), 0)
}

func TestCVFailedRetry(t *testing.T) {
	e := newEnv(t)
	a := e.seedVacancy(4001, "Go Dev", 70)
	e.event(events.TopicMatchApproved, events.MatchApproved{VacancyID: a})
	card := e.card(a)
	e.press(card, fmt.Sprintf("prep:%d", a))
	e.event(events.TopicCVFailed, events.CVFailed{VacancyID: a, Error: "tectonic <exit 1>", ChatID: testChat, ReplyTo: card})
	fail := e.msg.last()
	eq(t, "fail reply_to", fail.replyTo(), card)
	mustContain(t, fail.Msg.Text, "Не удалось", "tectonic &lt;exit 1&gt;")
	eq(t, "retry button", fmt.Sprint(fail.keyboard()), fmt.Sprintf("[[{🔁 Повторить prep:%d }]]", a))
	eq(t, "status", e.status(a), StatusCVFailed)
	eq(t, "card markup after failure", fmt.Sprint(e.msg.edits[card]), fmt.Sprint(failedKeyboard(a)))

	eq(t, "retry", e.press(fail.ID, fmt.Sprintf("prep:%d", a)), "Готовлю резюме")
	eq(t, "requests", len(e.cvRequests()), 2)
	eq(t, "retry key", e.num(`SELECT count(*) FROM events WHERE dedup_key = $1`, fmt.Sprintf("cvreq:%d:v1:retry1", a)), int64(1))
	eq(t, "status", e.status(a), StatusPreparing)
}

func TestForeignChatDenied(t *testing.T) {
	e := newEnv(t)
	a := e.seedVacancy(5001, "Go Dev", 70)
	e.event(events.TopicMatchApproved, events.MatchApproved{VacancyID: a})
	card := e.card(a)
	n := e.msg.count()
	if err := e.svc.HandleCallback(e.ctx, Callback{ID: "x", ChatID: 999, MessageID: card, Data: fmt.Sprintf("prep:%d", a)}); err != nil {
		t.Fatal(err)
	}
	eq(t, "answer", e.msg.lastAnswer(), "⛔ Нет доступа")
	eq(t, "status unchanged", e.status(a), StatusSent)
	if err := e.svc.HandleMessage(e.ctx, Incoming{ChatID: 999, Text: "/stats"}); err != nil {
		t.Fatal(err)
	}
	eq(t, "nothing sent", e.msg.count(), n)
	eq(t, "no events", len(e.cvRequests()), 0)
}

func TestCommands(t *testing.T) {
	e := newEnv(t)
	a := e.seedVacancy(6001, "Go Dev", 70)
	e.event(events.TopicMatchApproved, events.MatchApproved{VacancyID: a})
	e.press(e.card(a), fmt.Sprintf("defer:%d", a))
	e.say("дорого", 0)
	e.exec(`INSERT INTO ai_usage (service, purpose, model, cost_usd) VALUES ('matcher', 'match', 'claude-sonnet-5-5', 1.25)`)

	e.say("/start", 0)
	mustContain(t, e.msg.last().Msg.Text, "/queue", "Подготовить резюме")
	e.say("/stats", 0)
	mustContain(t, e.msg.last().Msg.Text, "отложены: 1", "Оценено AI: 1", "$1.25 из $90.00", "чтений 0/800", "sender:", "cv-editor:")
	e.say("/budget", 0)
	mustContain(t, e.msg.last().Msg.Text, "match (claude-sonnet-5-5): 1 вызовов, $1.25", "Остаток: $88.75", "раскрытий контактов 0/20")
	e.say("/deferred", 0)
	mustContain(t, e.msg.last().Msg.Text, "Go Dev", "дорого")
	e.say("/sync", 0)
	eq(t, "kv", e.num(`SELECT count(*) FROM kv WHERE key = $1 AND value ? 'requested_at'`, SyncRequestedKey), int64(1))
	e.say("/applied 12345", 0)
	mustContain(t, e.msg.last().Msg.Text, "нет в очереди")
	e.say("/applied", 0)
	mustContain(t, e.msg.last().Msg.Text, "Использование")
	e.say("/nope", 0)
	mustContain(t, e.msg.last().Msg.Text, "Неизвестная команда")
}

func TestHandleUpdateConversion(t *testing.T) {
	cb, in := FromUpdate(&models.Update{CallbackQuery: &models.CallbackQuery{ID: "c1", From: models.User{ID: 7}, Data: "prep:1",
		Message: models.MaybeInaccessibleMessage{Message: &models.Message{ID: 42, Chat: models.Chat{ID: testChat}}}}})
	if in != nil || cb == nil || cb.ChatID != testChat || cb.MessageID != 42 || cb.Data != "prep:1" || cb.FromID != 7 {
		t.Fatalf("callback = %+v", cb)
	}
	cb, in = FromUpdate(&models.Update{Message: &models.Message{ID: 5, Chat: models.Chat{ID: testChat}, Text: "hi",
		From: &models.User{ID: 7}, ReplyToMessage: &models.Message{ID: 4}}})
	if cb != nil || in == nil || in.ReplyTo != 4 || in.Text != "hi" || in.MessageID != 5 {
		t.Fatalf("incoming = %+v", in)
	}
	if cb, in := FromUpdate(&models.Update{EditedMessage: &models.Message{ID: 1}}); cb != nil || in != nil {
		t.Fatal("edited message must be ignored")
	}
}

func TestMatchApprovedMissingIsPermanent(t *testing.T) {
	e := newEnv(t)
	b, _ := json.Marshal(events.MatchApproved{VacancyID: 424242})
	err := e.svc.HandleEvent(e.ctx, events.Event{Topic: events.TopicMatchApproved, Payload: b})
	if !events.IsPermanent(err) {
		t.Fatalf("want permanent error, got %v", err)
	}
	if err := e.svc.HandleEvent(e.ctx, events.Event{Topic: "weird"}); !events.IsPermanent(err) {
		t.Fatalf("unknown topic: %v", err)
	}
}

// sendFailMessenger fails SendMessage/SendDocument calls whose text contains failOn.
type sendFailMessenger struct {
	*fakeMessenger
	failOn string
}

func (f *sendFailMessenger) SendMessage(ctx context.Context, m Message) (int64, error) {
	if f.failOn != "" && strings.Contains(m.Text, f.failOn) {
		return 0, fmt.Errorf("telegram: 500")
	}
	return f.fakeMessenger.SendMessage(ctx, m)
}

// prepared drives a vacancy to "CV v1 in review" and returns (vacancy, card, cv1, cv1 message).
func (e *env) prepared(hirifyID int64) (int64, int64, int64, int64) {
	e.t.Helper()
	a := e.seedVacancy(hirifyID, "Go Dev", 70)
	e.event(events.TopicMatchApproved, events.MatchApproved{VacancyID: a})
	card := e.card(a)
	e.press(card, fmt.Sprintf("prep:%d", a))
	cv1 := e.seedCV(a, 1)
	e.event(events.TopicCVReady, events.CVReady{VacancyID: a, CVVersionID: cv1, Version: 1})
	return a, card, cv1, e.msg.last().ID
}

func TestRefineFailureKeepsVersionUsable(t *testing.T) {
	e := newEnv(t)
	a, card, cv1, doc1 := e.prepared(7001)

	e.press(doc1, fmt.Sprintf("ref:%d", cv1))
	prompt := e.msg.last()
	e.say("убери Kafka", prompt.ID)
	eq(t, "status", e.status(a), StatusPreparing)
	reqs := e.cvRequests()
	eq(t, "requests", len(reqs), 2)

	// cv-editor fails the refinement (and, as it does, returns the vacancy to cv_review).
	e.exec(`UPDATE vacancies SET status = 'cv_review' WHERE id = $1`, a)
	e.event(events.TopicCVFailed, events.CVFailed{VacancyID: a, Error: "не поместилось"})
	fail := e.msg.last()
	eq(t, "status", e.status(a), StatusCVReview)
	mustContain(t, fail.Msg.Text, "Не удалось доработать", "v1 по-прежнему актуально", "Принять")
	eq(t, "fail reply_to", fail.replyTo(), card)
	eq(t, "cv buttons restored", fmt.Sprint(e.msg.edits[doc1]), fmt.Sprint(cvKeyboard(cv1)))
	eq(t, "card buttons cleared", len(e.msg.edits[card]), 0)
	reqID := e.num(`SELECT max(id) FROM events WHERE topic = $1`, events.TopicCVRequested)
	eq(t, "retry button", fmt.Sprint(fail.keyboard()), fmt.Sprintf("[[{🔁 Повторить правки rref:%d }]]", reqID))

	// "Повторить правки" re-sends the same feedback against the same version.
	eq(t, "rref", e.press(fail.ID, fmt.Sprintf("rref:%d", reqID)), "Повторяю доработку")
	reqs = e.cvRequests()
	if len(reqs) != 3 || reqs[2].BaseVersionID != cv1 || reqs[2].Feedback != "убери Kafka" {
		t.Fatalf("retry request = %+v", reqs)
	}
	eq(t, "status", e.status(a), StatusPreparing)
	eq(t, "double rref", e.press(fail.ID, fmt.Sprintf("rref:%d", reqID)), "Уже дорабатываю ⏳")
	eq(t, "requests", len(e.cvRequests()), 3)

	// That fails too; now a second, different refinement of the same version must go through
	// (it used to be swallowed by the per-version dedup key and strand the vacancy).
	e.exec(`UPDATE vacancies SET status = 'cv_review' WHERE id = $1`, a)
	e.event(events.TopicCVFailed, events.CVFailed{VacancyID: a, Error: "boom"})
	eq(t, "ref again", e.press(doc1, fmt.Sprintf("ref:%d", cv1)), "Напишите, что поправить")
	e.say("сократи summary", e.msg.last().ID)
	reqs = e.cvRequests()
	if len(reqs) != 4 || reqs[3].BaseVersionID != cv1 || reqs[3].Feedback != "сократи summary" {
		t.Fatalf("second refinement = %+v", reqs)
	}
	eq(t, "status", e.status(a), StatusPreparing)

	// And the user could still accept v1 after a failure.
	e.exec(`UPDATE vacancies SET status = 'cv_review' WHERE id = $1`, a)
	e.event(events.TopicCVFailed, events.CVFailed{VacancyID: a, Error: "boom"})
	eq(t, "accept v1", e.press(doc1, fmt.Sprintf("acc:%d", cv1)), "✅ Принято")
	eq(t, "status", e.status(a), StatusAccepted)
}

func TestRefineFailureWhileStillPreparing(t *testing.T) {
	// cv.failed arrives while the vacancy is still 'preparing' (older cv-editor or the status
	// update raced): the sender itself moves it back to cv_review, not cv_failed.
	e := newEnv(t)
	a, _, cv1, doc1 := e.prepared(7101)
	e.press(doc1, fmt.Sprintf("ref:%d", cv1))
	e.say("правка", e.msg.last().ID)
	e.event(events.TopicCVFailed, events.CVFailed{VacancyID: a, Error: "x"})
	eq(t, "status", e.status(a), StatusCVReview)
	eq(t, "prep refused", e.press(e.card(a), fmt.Sprintf("prep:%d", a)), "Резюме уже на проверке — см. сообщение с PDF")
}

func TestRefineCancelAndAcceptWhileAsking(t *testing.T) {
	e := newEnv(t)
	a, _, cv1, doc1 := e.prepared(7201)

	e.press(doc1, fmt.Sprintf("ref:%d", cv1))
	prompt := e.msg.last()
	eq(t, "cancel", e.press(doc1, fmt.Sprintf("rcan:%d", cv1)), "Доработка отменена")
	eq(t, "buttons restored", fmt.Sprint(e.msg.edits[doc1]), fmt.Sprint(cvKeyboard(cv1)))
	eq(t, "open inputs", e.num(`SELECT count(*) FROM pending_inputs WHERE resolved_at IS NULL`), int64(0))
	// A late reply to the cancelled prompt does not start a paid refinement.
	e.say("ок", prompt.ID)
	eq(t, "requests", len(e.cvRequests()), 1)
	eq(t, "status", e.status(a), StatusCVReview)
	eq(t, "cancel again", e.press(doc1, fmt.Sprintf("rcan:%d", cv1)), "Кнопки восстановлены")

	// Pressing Доработать and then Принять (kept on the CV) accepts and closes the question.
	e.press(doc1, fmt.Sprintf("ref:%d", cv1))
	eq(t, "accept", e.press(doc1, fmt.Sprintf("acc:%d", cv1)), "✅ Принято")
	eq(t, "status", e.status(a), StatusAccepted)
	eq(t, "open inputs", e.num(`SELECT count(*) FROM pending_inputs WHERE resolved_at IS NULL`), int64(0))
}

func TestRefinePromptSendFailureKeepsButtons(t *testing.T) {
	e := newEnv(t)
	_, _, cv1, doc1 := e.prepared(7301)
	fm := &sendFailMessenger{fakeMessenger: e.msg, failOn: "Что поправить"}
	e.svc.msg = fm
	err := e.svc.HandleCallback(e.ctx, Callback{ID: "z", ChatID: testChat, MessageID: doc1, Data: fmt.Sprintf("ref:%d", cv1)})
	if err == nil {
		t.Fatal("expected send error")
	}
	if _, touched := e.msg.edits[doc1]; touched {
		t.Fatalf("CV buttons changed although the question was not sent: %v", e.msg.edits[doc1])
	}
	eq(t, "open inputs", e.num(`SELECT count(*) FROM pending_inputs WHERE resolved_at IS NULL`), int64(0))
	fm.failOn = ""
	eq(t, "retry works", e.press(doc1, fmt.Sprintf("ref:%d", cv1)), "Напишите, что поправить")
}

func TestAcceptDeliveryFailureNotifies(t *testing.T) {
	e := newEnv(t)
	a, _, cv1, doc1 := e.prepared(7401)
	e.svc.msg = &sendFailMessenger{fakeMessenger: e.msg, failOn: "Принято: "}
	err := e.svc.HandleCallback(e.ctx, Callback{ID: "y", ChatID: testChat, MessageID: doc1, Data: fmt.Sprintf("acc:%d", cv1)})
	if err == nil {
		t.Fatal("expected delivery error")
	}
	eq(t, "status", e.status(a), StatusAccepted)
	last := e.msg.last()
	mustContain(t, last.Msg.Text, "не удалось отправить итог", fmt.Sprintf("/reveal %d", a))
	eq(t, "fallback reply_to", last.replyTo(), doc1)
}

func TestDeferredListOnlyCurrent(t *testing.T) {
	e := newEnv(t)
	a := e.seedVacancy(7501, "Was deferred", 70)
	b := e.seedVacancy(7502, "Still deferred", 70)
	for _, v := range []int64{a, b} {
		e.event(events.TopicMatchApproved, events.MatchApproved{VacancyID: v})
		e.press(e.card(v), fmt.Sprintf("defer:%d", v))
		e.say(fmt.Sprintf("причина %d", v), e.msg.last().ID)
	}
	e.press(e.card(a), fmt.Sprintf("prep:%d", a)) // "Всё же подготовить"
	e.say("/deferred", 0)
	out := e.msg.last().Msg.Text
	mustContain(t, out, "Still deferred")
	if strings.Contains(out, "Was deferred") {
		t.Errorf("/deferred lists a vacancy that is being prepared:\n%s", out)
	}
}

func TestPublishDuplicateKeyDoesNotStrand(t *testing.T) {
	e := newEnv(t)
	a := e.seedVacancy(7601, "Go Dev", 70)
	e.event(events.TopicMatchApproved, events.MatchApproved{VacancyID: a})
	// Pre-create the key the next prepare will use, as a stale duplicate would.
	if _, err := events.Publish(e.ctx, e.pool, events.TopicCVRequested, events.CVRequested{VacancyID: a}, fmt.Sprintf("cvreq:%d:v1:retry1", a)); err != nil {
		t.Fatal(err)
	}
	e.exec(`DELETE FROM events WHERE dedup_key = $1`, fmt.Sprintf("cvreq:%d:v1", a))
	err := e.svc.HandleCallback(e.ctx, Callback{ID: "d", ChatID: testChat, MessageID: e.card(a), Data: fmt.Sprintf("prep:%d", a)})
	if err == nil {
		t.Fatal("expected duplicate-key error")
	}
	eq(t, "status unchanged", e.status(a), StatusSent)
}
