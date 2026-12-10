// Package e2e runs the whole pipeline in one process against a real Postgres:
// fake Hirify (httptest) -> syncer -> matcher (real claude client vs a fake Messages API)
// -> sender (fake Telegram) -> cveditor (real tectonic if TECTONIC_BIN works, else a fake
// renderer) -> sender -> apply queue -> web (public PDF link).
//
// Skips without TEST_DATABASE_URL.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jobpilot/internal/budget"
	"jobpilot/internal/claude"
	"jobpilot/internal/config"
	"jobpilot/internal/cveditor"
	"jobpilot/internal/cvrender"
	"jobpilot/internal/events"
	"jobpilot/internal/hirify"
	"jobpilot/internal/matching"
	"jobpilot/internal/syncer"
	"jobpilot/internal/telegram"
	"jobpilot/internal/testpg"
	"jobpilot/internal/web"
)

const (
	chatID    int64 = 4242
	hirifyKey       = "hk-test"
	claudeKey       = "sk-test"
	titleA          = "Senior Go Engineer Aurora"
	titleB          = "Senior Go Engineer Borealis"
	titleC          = "Junior Java Developer Cobalt"
)

// ---------------------------------------------------------------- fake Hirify

type fakeVac struct {
	ID      int64
	Title   string
	Desc    string
	Created time.Time
}

type fakeHirify struct {
	mu      sync.Mutex
	vacs    []fakeVac // newest first
	reads   map[int64]int
	reveals map[int64]int
}

func (f *fakeHirify) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != "Bearer "+hirifyKey {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"unauthorized","message":"bad key"}}`))
		return
	}
	const prefix = "/api/agent/vacancies"
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case r.Method == http.MethodGet && r.URL.Path == prefix:
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		page, per = max(page, 1), max(per, 1)
		lo, hi := min((page-1)*per, len(f.vacs)), min(page*per, len(f.vacs))
		cards := []map[string]any{}
		for _, v := range f.vacs[lo:hi] {
			cards = append(cards, map[string]any{
				"vacancy_id": v.ID, "title": v.Title, "slug": fmt.Sprintf("%d-slug", v.ID),
				"company_masked": true, "remote_type": "global", "english_level": "b2",
				"skills": []string{"go", "kafka"},
			})
		}
		write(map[string]any{"ok": true, "data": cards, "meta": map[string]any{
			"page": page, "per_page": per, "total": len(f.vacs), "last_page": max(1, (len(f.vacs)+per-1)/per), "mode": "compact"}})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reveal"):
		id, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix+"/"), "/reveal"), 10, 64)
		f.reveals[id]++
		write(map[string]any{"ok": true, "data": map[string]any{
			"contacts": []map[string]any{{"type": "email", "value": fmt.Sprintf("hr%d@acme.io", id)}, {"type": "telegram", "value": "@acme_hr"}},
		}, "meta": map[string]any{"quota": map[string]any{"action": "reveal", "limit": 200, "used": 1, "remaining": 199}}})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, prefix+"/"):
		id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, prefix+"/"), 10, 64)
		i := slices.IndexFunc(f.vacs, func(v fakeVac) bool { return v.ID == id })
		if i < 0 {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"not_found","message":"Vacancy not found"}}`))
			return
		}
		f.reads[id]++
		v := f.vacs[i]
		ts := v.Created.UTC().Format(time.RFC3339)
		write(map[string]any{"ok": true, "data": map[string]any{
			"vacancy_id": v.ID, "id": v.ID, "title": v.Title, "slug": fmt.Sprintf("%d-slug", v.ID),
			"url": fmt.Sprintf("https://hirify.me/jobs/%d", v.ID), "company": "Acme " + strconv.FormatInt(v.ID, 10),
			"description": v.Desc, "description_format": "text", "remote_type": "global", "english_level": "b2",
			"can_apply_directly": true, "created_at": ts, "updated_at": ts,
			"skills": []string{"go", "kafka"},
		}, "meta": map[string]any{"charged": f.reads[id] == 1, "quota": map[string]any{
			"action": "vacancy_opens", "limit": 1000, "used": len(f.reads), "remaining": 1000 - len(f.reads)}}})
	default:
		w.WriteHeader(404)
	}
}

func (f *fakeHirify) counts() (reads, reveals map[int64]int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps(f.reads), maps(f.reveals)
}

func maps(m map[int64]int) map[int64]int {
	out := make(map[int64]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// ------------------------------------------------- fake Anthropic Messages API

type fakeClaude struct {
	t       *testing.T
	mu      sync.Mutex
	calls   map[string]int // tool name -> calls
	cvUsers []string       // user messages of submit_cv calls
}

func (f *fakeClaude) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/messages" || r.Header.Get("X-Api-Key") != claudeKey {
		f.t.Errorf("fake claude: unexpected request %s key=%q", r.URL.Path, r.Header.Get("X-Api-Key"))
		w.WriteHeader(400)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Model string `json:"model"`
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.Tools) != 1 || len(req.Messages) == 0 {
		f.t.Errorf("fake claude: bad request: %v %s", err, body)
		w.WriteHeader(400)
		return
	}
	user := messageText(req.Messages[len(req.Messages)-1].Content)
	tool := req.Tools[0].Name

	var input any
	f.mu.Lock()
	f.calls[tool]++
	switch tool {
	case matching.ToolName:
		input = matchFor(user)
	case cveditor.ToolName:
		f.cvUsers = append(f.cvUsers, user)
		doc := cvrender.SampleDocument()
		doc.Summary = fmt.Sprintf("Tailored summary, iteration %d.", len(f.cvUsers))
		input = doc
	default:
		f.t.Errorf("fake claude: unknown tool %q", tool)
	}
	f.mu.Unlock()

	in, _ := json.Marshal(input)
	resp := fmt.Sprintf(`{"id":"msg_e2e","type":"message","role":"assistant","model":%q,
"content":[{"type":"tool_use","id":"toolu_e2e","name":%q,"input":%s}],
"stop_reason":"tool_use","stop_sequence":null,
"usage":{"input_tokens":1000,"output_tokens":200,"cache_read_input_tokens":5000,"cache_creation_input_tokens":0}}`,
		req.Model, tool, in)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(resp))
}

func (f *fakeClaude) count(tool string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[tool]
}

func messageText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &blocks)
	var b strings.Builder
	for _, x := range blocks {
		b.WriteString(x.Text)
	}
	return b.String()
}

func matchFor(user string) matching.Result {
	switch {
	case strings.Contains(user, titleA):
		return matching.Result{Score: 86, Verdict: "Сильное совпадение", Summary: "Go + распределённые системы",
			Pros: []string{"Go"}, Cons: []string{}, Nuances: []string{"Уточнить часовой пояс"}, Dealbreakers: []string{}}
	case strings.Contains(user, titleB):
		return matching.Result{Score: 72, Verdict: "Хорошее совпадение", Summary: "Backend на Go",
			Pros: []string{"Go"}, Cons: []string{"Финтех"}, Nuances: []string{}, Dealbreakers: []string{}}
	default:
		return matching.Result{Score: 25, Verdict: "Не подходит", Summary: "Java, junior",
			Pros: []string{}, Cons: []string{"Java"}, Nuances: []string{}, Dealbreakers: []string{}}
	}
}

// ---------------------------------------------------------- fake Telegram

type sent struct {
	ID      int64
	Doc     bool
	Text    string
	ReplyTo int64
	KB      telegram.Keyboard
}

type fakeTG struct {
	mu      sync.Mutex
	next    int64
	sent    []sent
	parent  map[int64]int64 // every message (bot and user) -> reply_to
	edits   map[int64]telegram.Keyboard
	answers []string
}

func (f *fakeTG) add(s sent) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	s.ID = f.next
	f.sent = append(f.sent, s)
	f.parent[s.ID] = s.ReplyTo
	return s.ID
}

func (f *fakeTG) SendMessage(_ context.Context, m telegram.Message) (int64, error) {
	if m.ChatID != chatID {
		return 0, fmt.Errorf("wrong chat %d", m.ChatID)
	}
	return f.add(sent{Text: m.Text, ReplyTo: m.ReplyTo, KB: m.Keyboard}), nil
}

func (f *fakeTG) SendDocument(_ context.Context, d telegram.Document) (int64, error) {
	b, err := os.ReadFile(d.Path)
	if err != nil {
		return 0, err
	}
	if !bytes.HasPrefix(b, []byte("%PDF")) {
		return 0, fmt.Errorf("not a pdf: %s", d.Path)
	}
	return f.add(sent{Doc: true, Text: d.Caption, ReplyTo: d.ReplyTo, KB: d.Keyboard}), nil
}

func (f *fakeTG) EditMarkup(_ context.Context, _ int64, id int64, kb telegram.Keyboard) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.edits[id] = kb
	return nil
}

func (f *fakeTG) AnswerCallback(_ context.Context, _ string, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = append(f.answers, text)
	return nil
}

// userReply registers a user message (so reply chains through it resolve) and returns its id.
func (f *fakeTG) userReply(replyTo int64) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	f.parent[f.next] = replyTo
	return f.next
}

func (f *fakeTG) snapshot() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sent(nil), f.sent...)
}

// root follows reply_to links to the top of the thread.
func (f *fakeTG) root(id int64) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 0; i < 100; i++ {
		p, ok := f.parent[id]
		if !ok || p == 0 {
			return id
		}
		id = p
	}
	return -1
}

// ------------------------------------------------------------- fake renderer

type fakeBuilder struct{}

func (fakeBuilder) Build(_ context.Context, doc cvrender.Document) (cvrender.Result, error) {
	tex, err := cvrender.Render(doc, cvrender.Options{FontScale: 1})
	if err != nil {
		return cvrender.Result{}, err
	}
	pdf := []byte("%PDF-1.5\n% fake e2e pdf\n%%EOF\n")
	return cvrender.Result{Tex: tex, PDF: pdf, Pages: 1, FontScale: 1}, nil
}

// realBuilder returns a tectonic-backed builder when TECTONIC_BIN points at a working binary.
func realBuilder(t *testing.T, repo string) (cveditor.Builder, bool) {
	bin := os.Getenv("TECTONIC_BIN")
	if bin == "" {
		return nil, false
	}
	if _, err := exec.LookPath(bin); err != nil {
		t.Logf("TECTONIC_BIN=%q unusable (%v): using the fake renderer", bin, err)
		return nil, false
	}
	latex := filepath.Join(repo, filepath.FromSlash(config.DefaultLatexDir))
	if _, err := os.Stat(filepath.Join(latex, cvrender.ClassFile)); err != nil {
		t.Logf("%s has no %s: using the fake renderer", latex, cvrender.ClassFile)
		return nil, false
	}
	t.Logf("real tectonic rendering: bin=%s latex=%s", bin, latex)
	return cvrender.Builder{Compiler: cvrender.Compiler{Bin: bin}, LatexDir: latex}, true
}

// ------------------------------------------------------------------ helpers

func repoRoot(t *testing.T) string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeResources writes a fictional candidate (no personal data) in the RESOURCES_DIR layout.
func fakeResources(t *testing.T) string {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "master_cv.md"), "# Alex Example\nSenior Go engineer.\n## Example Corp — Senior Go Engineer (2020 – Present)\n- Built Go services.\n")
	writeFile(t, filepath.Join(dir, "goals.md"), "Remote Senior Go roles.\n")
	for _, f := range cveditor.ReferenceFiles {
		writeFile(t, filepath.Join(dir, "reference", f), "# Reference CV\nAlex Example — Senior Go Engineer\n")
	}
	return dir
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

func scalar[T any](t *testing.T, pool *pgxpool.Pool, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("query %q: %v", sql, err)
	}
	return v
}

// waitIdle waits until no delivery is pending or processing for a few consecutive polls.
func waitIdle(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	quiet := 0
	for time.Now().Before(deadline) {
		st, err := events.Stats(context.Background(), pool)
		if err != nil {
			t.Fatal(err)
		}
		busy := 0
		for _, s := range st {
			busy += s.Pending + s.Processing
			if s.Dead > 0 {
				var lastErr string
				_ = pool.QueryRow(context.Background(), `SELECT coalesce(last_error,'') FROM deliveries WHERE status='dead' LIMIT 1`).Scan(&lastErr)
				t.Fatalf("dead deliveries for %s: %s", s.Consumer, lastErr)
			}
		}
		if busy == 0 {
			if quiet++; quiet >= 3 {
				return
			}
		} else {
			quiet = 0
		}
		time.Sleep(100 * time.Millisecond)
	}
	st, _ := events.Stats(context.Background(), pool)
	t.Fatalf("pipeline not idle after timeout: %+v", st)
}

// ---------------------------------------------------------------------- test

func TestPipelineEndToEnd(t *testing.T) {
	pool := testpg.New(t) // skips without TEST_DATABASE_URL
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	repo := repoRoot(t)
	logger := slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelWarn}))

	now := time.Now()
	hf := &fakeHirify{reads: map[int64]int{}, reveals: map[int64]int{}, vacs: []fakeVac{
		{ID: 9001, Title: titleA, Desc: "Go, Kafka, Postgres, Kubernetes. Remote.", Created: now.Add(-2 * time.Hour)},
		{ID: 9002, Title: titleB, Desc: "Go backend for payments. Remote.", Created: now.Add(-3 * time.Hour)},
		{ID: 9003, Title: titleC, Desc: "Java 8, Spring, office only.", Created: now.Add(-4 * time.Hour)},
	}}
	hSrv := httptest.NewServer(hf)
	t.Cleanup(hSrv.Close)
	hc := hirify.New(hSrv.URL, hirifyKey, hirify.WithRateLimits(1000, 1000), hirify.WithRetry(1, time.Millisecond), hirify.WithLogger(logger))

	fc := &fakeClaude{t: t, calls: map[string]int{}}
	cSrv := httptest.NewServer(fc)
	t.Cleanup(cSrv.Close)
	ledger := &budget.Ledger{Pool: pool, LimitUSD: 90}
	newAI := func(service string) *claude.Client {
		return claude.New(claudeKey, ledger, 90, service, claude.WithBaseURL(cSrv.URL), claude.WithMaxRetries(0), claude.WithLogger(logger))
	}

	resources := fakeResources(t)
	storage := t.TempDir()

	// --- syncer: init run, then a periodic run must not duplicate anything.
	sy := &syncer.Syncer{
		Pool: pool, Hirify: hc, Logger: logger, DailyReadBudget: 800, InitOnStart: true,
		Search: syncer.SearchConfig{Filters: map[string]string{"skills": "go"}, PeriodicPeriod: "day",
			InitPeriod: "month", InitLookbackDays: 14, PerPage: 50},
	}
	res, err := sy.RunOnce(ctx, syncer.KindInit, "")
	if err != nil {
		t.Fatalf("init sync: %v", err)
	}
	if res.Status != syncer.RunDone || res.NewVacancies != 3 || res.Detailed != 3 || res.Events != 1 {
		t.Fatalf("init sync result = %+v", res)
	}

	// --- services.
	system, err := matching.LoadSystem(filepath.Join(repo, "prompts", "match_system.md"), resources)
	if err != nil {
		t.Fatal(err)
	}
	matcher := &matching.Matcher{Pool: pool, LLM: newAI("matcher"), System: system, Model: "claude-sonnet-5-5",
		Effort: "low", Threshold: 60, Concurrency: 2, Logger: logger}

	prompts, err := cveditor.LoadPrompts(filepath.Join(repo, "prompts"), resources)
	if err != nil {
		t.Fatal(err)
	}
	builder, real := realBuilder(t, repo)
	if !real {
		builder = fakeBuilder{}
	}
	editor := &cveditor.Service{Pool: pool, AI: newAI("cveditor"), Builder: builder, Prompts: prompts,
		Model: "claude-opus-5-5", StorageDir: storage, MaxAttempts: 3, Logger: logger}

	tg := &fakeTG{next: 1000, parent: map[int64]int64{}, edits: map[int64]telegram.Keyboard{}}
	const publicBase = "https://jobs.example.test"
	sender := telegram.New(pool, tg, hc, telegram.Config{ChatID: chatID, PublicBaseURL: publicBase, StorageDir: storage,
		AIBudgetUSD: 90, MatchThreshold: 60, DailyReadBudget: 800, DailyRevealBudget: 20}, logger)

	var wg sync.WaitGroup
	for _, c := range []*events.Consumer{
		{Pool: pool, Name: events.ConsumerMatcher, Handler: matcher.Handle, Concurrency: 1},
		{Pool: pool, Name: events.ConsumerCVEditor, Handler: editor.Handle, Concurrency: 1, MaxAttempts: 3},
		{Pool: pool, Name: events.ConsumerSender, Handler: sender.HandleEvent, Concurrency: 1},
	} {
		c.Logger, c.PollInterval, c.RetryBase, c.RetryMax, c.ShutdownGrace = logger, 200*time.Millisecond, 50*time.Millisecond, time.Second, 5*time.Second
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.Run(ctx); err != nil {
				t.Errorf("consumer %s: %v", c.Name, err)
			}
		}()
	}
	t.Cleanup(func() { cancel(); wg.Wait() })

	waitIdle(t, pool)

	// Second sync: same vacancies -> no new rows, no new reads, no new events.
	readsBefore, _ := hf.counts()
	res2, err := sy.RunOnce(ctx, syncer.KindPeriodic, "")
	if err != nil {
		t.Fatalf("periodic sync: %v", err)
	}
	if res2.NewVacancies != 0 || res2.Events != 0 || res2.ReadsUsed != 0 {
		t.Fatalf("periodic sync result = %+v", res2)
	}
	readsAfter, _ := hf.counts()
	if fmt.Sprint(readsBefore) != fmt.Sprint(readsAfter) {
		t.Fatalf("second sync re-read vacancies: %v -> %v", readsBefore, readsAfter)
	}
	waitIdle(t, pool)

	if n := scalar[int](t, pool, `SELECT count(*) FROM vacancies`); n != 3 {
		t.Fatalf("vacancies = %d, want 3", n)
	}
	if n := scalar[int](t, pool, `SELECT count(*) FROM events WHERE topic = $1`, events.TopicVacanciesSynced); n != 1 {
		t.Fatalf("vacancies.synced events = %d, want 1", n)
	}
	for id, n := range readsAfter {
		if n != 1 {
			t.Errorf("hirify vacancy %d read %d times", id, n)
		}
	}

	vid := func(hirifyID int64) int64 {
		return scalar[int64](t, pool, `SELECT id FROM vacancies WHERE hirify_id = $1`, hirifyID)
	}
	vA, vB, vC := vid(9001), vid(9002), vid(9003)
	status := func(v int64) string { return scalar[string](t, pool, `SELECT status FROM vacancies WHERE id = $1`, v) }

	// Matcher: A and B approved and carded, C rejected and silent.
	if fc.count(matching.ToolName) != 3 {
		t.Fatalf("match calls = %d, want 3", fc.count(matching.ToolName))
	}
	if s := status(vC); s != matching.StatusRejected {
		t.Fatalf("C status = %s", s)
	}
	card := func(v int64) int64 {
		return scalar[int64](t, pool, `SELECT message_id FROM tg_messages WHERE vacancy_id = $1 AND kind = 'card'`, v)
	}
	cardA, cardB := card(vA), card(vB)
	if n := scalar[int](t, pool, `SELECT count(*) FROM tg_messages WHERE vacancy_id = $1`, vC); n != 0 {
		t.Fatalf("rejected vacancy got %d telegram messages", n)
	}
	for _, v := range []int64{vA, vB} {
		if s := status(v); s != telegram.StatusSent {
			t.Fatalf("vacancy %d status = %s, want sent", v, s)
		}
	}
	if n := scalar[int](t, pool, `SELECT count(*) FROM ai_usage WHERE purpose = 'match'`); n != 3 {
		t.Fatalf("ai_usage match rows = %d", n)
	}

	cbN := 0
	press := func(msgID int64, data string) {
		t.Helper()
		cbN++
		if err := sender.HandleCallback(ctx, telegram.Callback{ID: fmt.Sprint("cb", cbN), ChatID: chatID, MessageID: msgID, FromID: chatID, Data: data}); err != nil {
			t.Fatalf("callback %s: %v", data, err)
		}
	}
	reply := func(to int64, text string) {
		t.Helper()
		id := tg.userReply(to)
		if err := sender.HandleMessage(ctx, telegram.Incoming{ChatID: chatID, MessageID: id, ReplyTo: to, FromID: chatID, Text: text}); err != nil {
			t.Fatalf("reply %q: %v", text, err)
		}
	}
	promptFor := func(v int64, kind string) int64 {
		return scalar[int64](t, pool, `SELECT prompt_message_id FROM pending_inputs
			WHERE vacancy_id = $1 AND kind = $2 AND resolved_at IS NULL ORDER BY id DESC LIMIT 1`, v, kind)
	}

	// --- user: prepare A, defer B (with a reason).
	press(cardA, fmt.Sprintf("prep:%d", vA))
	press(cardB, fmt.Sprintf("defer:%d", vB))
	const reasonB = "Не интересен финтех"
	reply(promptFor(vB, "defer_reason"), reasonB)

	waitIdle(t, pool)
	if s := status(vA); s != "cv_review" {
		t.Fatalf("A status after CV v1 = %s", s)
	}
	if s := status(vB); s != telegram.StatusDeferred {
		t.Fatalf("B status = %s", s)
	}
	if r := scalar[string](t, pool, `SELECT coalesce(string_agg(reason, '|'), '') FROM deferrals WHERE vacancy_id = $1`, vB); r != reasonB {
		t.Fatalf("B deferral reason = %q", r)
	}
	if n := scalar[int](t, pool, `SELECT count(*) FROM deferrals WHERE vacancy_id = $1`, vA); n != 0 {
		t.Fatalf("A has %d deferrals", n)
	}

	cv := func(version int) (id int64, msg int64) {
		id = scalar[int64](t, pool, `SELECT id FROM cv_versions WHERE vacancy_id = $1 AND version = $2`, vA, version)
		msg = scalar[int64](t, pool, `SELECT message_id FROM tg_messages WHERE cv_version_id = $1 AND kind = 'cv'`, id)
		return id, msg
	}
	cv1, cv1Msg := cv(1)

	// --- user: refine A once, then accept v2.
	press(cv1Msg, fmt.Sprintf("ref:%d", cv1))
	const feedback = "Добавь больше про Kafka"
	reply(promptFor(vA, "refine_feedback"), feedback)
	waitIdle(t, pool)

	cv2, cv2Msg := cv(2)
	if fb := scalar[string](t, pool, `SELECT coalesce(feedback, '') FROM cv_versions WHERE id = $1`, cv2); fb != feedback {
		t.Fatalf("v2 feedback = %q", fb)
	}
	fc.mu.Lock()
	cvUsers := append([]string(nil), fc.cvUsers...)
	fc.mu.Unlock()
	if len(cvUsers) < 2 || !strings.Contains(cvUsers[len(cvUsers)-1], feedback) {
		t.Fatalf("refine request does not carry the feedback (%d cv calls)", len(cvUsers))
	}

	press(cv2Msg, fmt.Sprintf("acc:%d", cv2))
	// A double click must not reveal twice or duplicate anything.
	press(cv2Msg, fmt.Sprintf("acc:%d", cv2))
	waitIdle(t, pool)

	// --- assertions on the final state.
	if s := status(vA); s != telegram.StatusAccepted {
		t.Fatalf("A status = %s", s)
	}
	if s := scalar[string](t, pool, `SELECT status FROM cv_versions WHERE id = $1`, cv1); s != "superseded" {
		t.Fatalf("v1 status = %s", s)
	}
	if s := scalar[string](t, pool, `SELECT status FROM cv_versions WHERE id = $1`, cv2); s != "accepted" {
		t.Fatalf("v2 status = %s", s)
	}
	if n := scalar[int](t, pool, `SELECT count(*) FROM apply_queue WHERE vacancy_id = $1 AND cv_version_id = $2 AND status = 'todo'`, vA, cv2); n != 1 {
		t.Fatalf("apply_queue rows for A = %d", n)
	}
	if n := scalar[int](t, pool, `SELECT count(*) FROM apply_queue`); n != 1 {
		t.Fatalf("apply_queue rows = %d", n)
	}
	_, reveals := hf.counts()
	if len(reveals) != 1 || reveals[9001] != 1 {
		t.Fatalf("reveals = %v, want exactly one for 9001", reveals)
	}
	if c := scalar[string](t, pool, `SELECT coalesce(contacts::text, '') FROM vacancies WHERE id = $1`, vA); !strings.Contains(c, "hr9001@acme.io") {
		t.Fatalf("A contacts = %q", c)
	}
	if n := scalar[int](t, pool, `SELECT used FROM hirify_usage WHERE action = 'reveal'`); n != 1 {
		t.Fatalf("reveal budget used = %d", n)
	}

	// Accepted message carries the public link + contacts; the link is served by the web service.
	token := scalar[string](t, pool, `SELECT public_token FROM cv_versions WHERE id = $1`, cv2)
	var acceptedText string
	for _, m := range tg.snapshot() {
		if !m.Doc && strings.Contains(m.Text, "Принято") {
			acceptedText = m.Text
		}
	}
	if !strings.Contains(acceptedText, "hr9001@acme.io") || !strings.Contains(acceptedText, publicBase+"/cv/"+token+"/") {
		t.Fatalf("accepted message lacks contacts or public link:\n%s", acceptedText)
	}
	i := strings.Index(acceptedText, publicBase+"/cv/")
	link := acceptedText[i:]
	link = link[:strings.IndexByte(link, '"')]
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	webSrv := &web.Server{Pool: pool, StorageDir: storage, PublicBaseURL: publicBase, AdminUser: "u", AdminPassword: "p", Logger: logger}
	rec := httptest.NewRecorder()
	webSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u.Path, nil))
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/pdf" || !bytes.HasPrefix(rec.Body.Bytes(), []byte("%PDF")) {
		t.Fatalf("public CV link %s -> %d %s", u.Path, rec.Code, rec.Header().Get("Content-Type"))
	}

	// Threading: every bot message belongs to exactly one vacancy thread, rooted at that vacancy's card.
	thread := map[int64]int64{} // message id -> vacancy id, from tg_messages
	rows, err := pool.Query(ctx, `SELECT message_id, vacancy_id FROM tg_messages`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var m, v int64
		if err := rows.Scan(&m, &v); err != nil {
			t.Fatal(err)
		}
		thread[m] = v
	}
	rows.Close()
	cards := map[int64]int64{cardA: vA, cardB: vB}
	var aMsgs int
	for _, m := range tg.snapshot() {
		root := tg.root(m.ID)
		rv, ok := cards[root]
		if !ok {
			t.Errorf("bot message %d (%q) is not threaded under a card (root %d)", m.ID, firstLine(m.Text), root)
			continue
		}
		if v, recorded := thread[m.ID]; recorded && v != rv {
			t.Errorf("message %d recorded for vacancy %d but threaded under vacancy %d's card", m.ID, v, rv)
		}
		if rv == vA {
			aMsgs++
		}
	}
	// A: card, "preparing" note, CV v1, refine prompt, "refining" note, CV v2, accepted text, accepted PDF.
	if aMsgs < 7 {
		t.Errorf("only %d messages in A's thread", aMsgs)
	}
	if n := scalar[int](t, pool, `SELECT count(*) FROM tg_messages WHERE vacancy_id = $1 AND kind = 'cv'`, vA); n != 2 {
		t.Errorf("CV messages for A = %d, want 2", n)
	}
	if n := scalar[int](t, pool, `SELECT count(*) FROM pending_inputs WHERE resolved_at IS NULL`); n != 0 {
		t.Errorf("open pending inputs = %d", n)
	}
	if fc.count(cveditor.ToolName) != 2 {
		t.Errorf("cv calls = %d, want 2 (generate + refine, no shortening)", fc.count(cveditor.ToolName))
	}
	t.Logf("e2e ok: real tectonic=%v, telegram messages=%d, A thread=%d, ai spent=$%.4f",
		real, len(tg.snapshot()), aMsgs, scalar[float64](t, pool, `SELECT coalesce(sum(cost_usd),0)::float8 FROM ai_usage`))
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
