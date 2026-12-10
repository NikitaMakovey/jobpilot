package setup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"jobpilot/internal/syncer"
)

func newTestDir(t *testing.T, withResources bool) string {
	dir := t.TempDir()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(dir, ".env.example"), []byte(exampleEnv+
		"PUBLIC_BASE_URL=https://jobs.example.com\nADMIN_USER=admin\nADMIN_PASSWORD=\nDATABASE_URL=postgres://jobpilot:change-me@127.0.0.1:5432/jobpilot?sslmode=disable\nHIRIFY_KEY=\n"), 0o644))
	must(os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("resources/private/\n"), 0o644))
	if withResources {
		must(os.MkdirAll(filepath.Join(dir, "resources/private"), 0o755))
		must(os.WriteFile(filepath.Join(dir, "resources/private/master_cv.md"), []byte("# CV"), 0o644))
		must(os.WriteFile(filepath.Join(dir, "resources/private/profile.md"), []byte("# me"), 0o644))
	}
	return dir
}

func assertNoSecrets(t *testing.T, out string) {
	t.Helper()
	for _, s := range []string{testAnthropicKey, testTGToken, testHirifyKey} {
		if strings.Contains(out, s) {
			t.Fatalf("secret %s leaked into output:\n%s", Mask(s), out)
		}
	}
}

func TestBatch(t *testing.T) {
	dir := newTestDir(t, true)
	now := itoa(time.Now().Unix())
	f := &fakeServices{updates: `[{"update_id":8,"message":{"date":1,"text":"/start","chat":{"id":444,"type":"private","first_name":"Old"}}},` +
		`{"update_id":9,"message":{"date":` + now + `,"text":"/start@bot","chat":{"id":-100,"type":"group","title":"G"}}},` +
		`{"update_id":10,"message":{"date":` + now + `,"text":"/start","chat":{"id":555,"type":"private","first_name":"Alex"}}}]`}
	api, base := newTestAPI(t, f)
	var out bytes.Buffer
	s, err := Open(Options{Dir: dir, API: api, Out: &out, Timezone: func() string { return "Europe/Berlin" }})
	if err != nil {
		t.Fatal(err)
	}
	creds := "export ANTHROPIC_API_KEY=" + testAnthropicKey + "\nTELEGRAM_BOT_TOKEN='" + testTGToken + "'\nHIRIFY_KEY=\"" + testHirifyKey + "\"\nHIRIFY_BASE_URL=" + base + "\n"
	ok, err := s.Batch(context.Background(), strings.NewReader(creds), "creds.env")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatalf("batch not ok:\n%s", out.String())
	}
	assertNoSecrets(t, out.String())
	if !strings.Contains(out.String(), "✅  TELEGRAM_CHAT_ID") && !strings.Contains(out.String(), "555") {
		t.Errorf("chat id not reported:\n%s", out.String())
	}
	env, _, err := LoadEnv(filepath.Join(dir, ".env"), "")
	if err != nil {
		t.Fatal(err)
	}
	if env.Value("TELEGRAM_CHAT_ID") != "555" || env.Value("ANTHROPIC_API_KEY") != testAnthropicKey ||
		env.Value("USER_TIMEZONE") != "Europe/Berlin" || env.Value("PUBLIC_BASE_URL") != "http://localhost:8080" {
		t.Fatalf("env:\n%s", env.Bytes())
	}
	pg := env.Value("POSTGRES_PASSWORD")
	if IsPlaceholder("POSTGRES_PASSWORD", pg) || len(pg) != 48 || !strings.Contains(env.Value("DATABASE_URL"), ":"+pg+"@127.0.0.1:5432/jobpilot") {
		t.Fatalf("postgres: %q / %q", pg, env.Value("DATABASE_URL"))
	}
	if len(env.Value("ADMIN_PASSWORD")) != 32 {
		t.Fatalf("admin password not generated")
	}
	if len(f.sent) != 1 {
		t.Errorf("test message not sent")
	}
	gi, _ := os.ReadFile(filepath.Join(dir, ".gitignore"))
	if !strings.Contains(string(gi), "\n.env\n") {
		t.Errorf(".gitignore = %q", gi)
	}

	// Re-running keeps generated passwords; empty values never erase working ones.
	s2, _ := Open(Options{Dir: dir, API: api, Out: &bytes.Buffer{}})
	rerun := "AI_BUDGET_USD=50\nHIRIFY_KEY=\nPOSTGRES_PASSWORD=\nTELEGRAM_CHAT_ID=\nUSER_TIMEZONE=Local\nPUBLIC_BASE_URL=jobs.friend.dev\n"
	if _, err := s2.Batch(context.Background(), strings.NewReader(rerun), "stdin"); err != nil {
		t.Fatal(err)
	}
	env2, _, _ := LoadEnv(filepath.Join(dir, ".env"), "")
	if env2.Value("POSTGRES_PASSWORD") != pg || env2.Value("AI_BUDGET_USD") != "50" || env2.Value("HIRIFY_KEY") != testHirifyKey ||
		env2.Value("TELEGRAM_CHAT_ID") != "555" {
		t.Fatalf("rerun changed passwords, keys or lost budget:\n%s", env2.Bytes())
	}
	if env2.Value("USER_TIMEZONE") == "Local" {
		t.Errorf("USER_TIMEZONE=Local accepted")
	}
	if env2.Value("PUBLIC_BASE_URL") != "https://jobs.friend.dev" || env2.Value("CADDY_DOMAIN") != "jobs.friend.dev" {
		t.Errorf("domain: %q / %q", env2.Value("PUBLIC_BASE_URL"), env2.Value("CADDY_DOMAIN"))
	}
}

func TestBatchAmbiguousStartNotSaved(t *testing.T) {
	dir := newTestDir(t, true)
	now := itoa(time.Now().Unix())
	f := &fakeServices{updates: `[{"update_id":1,"message":{"date":` + now + `,"text":"/start","chat":{"id":1,"type":"private","first_name":"A"}}},` +
		`{"update_id":2,"message":{"date":` + now + `,"text":"/start","chat":{"id":2,"type":"private","first_name":"B"}}}]`}
	api, _ := newTestAPI(t, f)
	var out bytes.Buffer
	s, _ := Open(Options{Dir: dir, API: api, Out: &out, Timezone: func() string { return "UTC" }})
	if _, err := s.Batch(context.Background(), strings.NewReader("TELEGRAM_BOT_TOKEN="+testTGToken+"\n"), "stdin"); err != nil {
		t.Fatal(err)
	}
	if v := s.Env().Value("TELEGRAM_CHAT_ID"); v != "" && v != "0" {
		t.Fatalf("chat id saved from an ambiguous /start: %s", v)
	}
	if len(f.sent) != 0 {
		t.Fatalf("message sent to an unconfirmed chat")
	}
}

func TestHirifyRejectsOtherSecrets(t *testing.T) {
	dir := newTestDir(t, true)
	f := &fakeServices{updates: "[]"}
	api, base := newTestAPI(t, f)
	s, _ := Open(Options{Dir: dir, API: api, Out: &bytes.Buffer{}})
	s.Env().Set("HIRIFY_BASE_URL", base)
	for _, v := range []string{testAnthropicKey, testTGToken} {
		if _, err := s.validateHirify(context.Background(), v); err == nil || !errors.Is(err, ErrUnauthorized) {
			t.Errorf("validateHirify(%s) = %v", Mask(v), err)
		}
	}
	s.Env().Set("HIRIFY_BASE_URL", "http://hirify.evil.example")
	if _, err := s.validateHirify(context.Background(), testHirifyKey); err == nil {
		t.Errorf("plain http base accepted")
	}
}

func TestCheckFlagsSampleResources(t *testing.T) {
	dir := newTestDir(t, false)
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dir, "examples/resources"), 0o755))
	must(os.MkdirAll(filepath.Join(dir, "resources/private"), 0o755))
	sample := []byte("# Alex Example\nGo developer\n")
	must(os.WriteFile(filepath.Join(dir, "examples/resources/master_cv.md"), sample, 0o644))
	must(os.WriteFile(filepath.Join(dir, "examples/resources/profile.md"), []byte("sample profile\n"), 0o644))
	must(os.WriteFile(filepath.Join(dir, "resources/private/master_cv.md"), sample, 0o644))
	must(os.WriteFile(filepath.Join(dir, "resources/private/profile.md"), []byte("sample profile\n"), 0o644))
	s, _ := Open(Options{Dir: dir, API: &HTTPAPI{}, Out: &bytes.Buffer{}, NoVerify: true})
	got := map[string]Status{}
	for _, it := range s.fileItems() {
		got[filepath.Base(it.Name)] = it.Status
	}
	if got["master_cv.md"] != StatusFail || got["profile.md"] != StatusWarn {
		t.Fatalf("sample files not flagged: %v", got)
	}
	must(os.WriteFile(filepath.Join(dir, "resources/private/master_cv.md"), []byte("# Real Person\n"), 0o644))
	must(os.WriteFile(filepath.Join(dir, "resources/private/profile.md"), []byte("my profile\n"), 0o644))
	for _, it := range s.fileItems() {
		if strings.HasSuffix(it.Name, ".md") && it.Status != StatusOK {
			t.Errorf("%s = %v after editing", it.Name, it.Status)
		}
	}
}

func TestEnvRowUsesEnvFileName(t *testing.T) {
	dir := newTestDir(t, true)
	p := filepath.Join(dir, ".env.server")
	if err := os.WriteFile(p, []byte("A=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	s, _ := Open(Options{Dir: dir, EnvPath: p, API: &HTTPAPI{}, Out: &bytes.Buffer{}, NoVerify: true})
	for _, it := range s.fileItems() {
		if it.Name == ".env.server" {
			if !strings.Contains(it.Note, "chmod 600 .env.server") {
				t.Errorf("note = %q", it.Note)
			}
			return
		}
	}
	t.Fatalf("no .env.server row")
}

func TestBatchBadKeyFails(t *testing.T) {
	dir := newTestDir(t, true)
	api, _ := newTestAPI(t, &fakeServices{updates: "[]"})
	var out bytes.Buffer
	s, _ := Open(Options{Dir: dir, API: api, Out: &out, Timezone: func() string { return "UTC" }})
	ok, err := s.Batch(context.Background(), strings.NewReader("ANTHROPIC_API_KEY=sk-ant-wrongwrongwrongwrong\n"), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatalf("want failure:\n%s", out.String())
	}
	if strings.Contains(out.String(), "wrongwrongwrong") {
		t.Fatalf("bad key leaked:\n%s", out.String())
	}
}

func TestCheckMissingEnv(t *testing.T) {
	dir := newTestDir(t, false)
	var out bytes.Buffer
	s, _ := Open(Options{Dir: dir, API: &HTTPAPI{}, Out: &out, NoVerify: true})
	if s.Check(context.Background()) {
		t.Fatalf("check passed without .env:\n%s", out.String())
	}
	for _, want := range []string{"master_cv.md", "profile.md", "search.json"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("checklist misses %s:\n%s", want, out.String())
		}
	}
}

func TestFindStart(t *testing.T) {
	ups := []TGUpdate{
		{UpdateID: 1, Message: &TGMessage{Date: 50, Text: "/start", Chat: TGChat{ID: 1, Type: "private"}}},
		{UpdateID: 2, Message: &TGMessage{Date: 200, Text: "hello", Chat: TGChat{ID: 2, Type: "private"}}},
		{UpdateID: 3, Message: &TGMessage{Date: 300, Text: "/start@my_bot", Chat: TGChat{ID: 3, Type: "private"}}},
		{UpdateID: 4},
		{UpdateID: 5, Message: &TGMessage{Date: 400, Text: "/start@my_bot", Chat: TGChat{ID: -5, Type: "group"}}},
	}
	if c, ok := findStart(ups, 0); !ok || c.ID != 3 {
		t.Errorf("latest = %v %v", c, ok)
	}
	if cs := startChats(ups, 0); len(cs) != 2 {
		t.Errorf("startChats = %v", cs)
	}
	if _, ok := findStart(ups[:2], 100); ok {
		t.Errorf("old /start accepted")
	}
	if nextOffset(ups, 0) != 6 {
		t.Errorf("offset")
	}
}

// TestWizard drives the interactive flow end to end with scripted answers.
func TestWizard(t *testing.T) {
	dir := newTestDir(t, true)
	f := &fakeServices{updates: `[{"update_id":9,"message":{"date":` + itoa(time.Now().Unix()) + `,"text":"/start","chat":{"id":777,"type":"private","first_name":"Sam"}}}]`}
	api, base := newTestAPI(t, f)
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("HIRIFY_BASE_URL="+base+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	answers := strings.Join([]string{
		"sk-ant-wrongwrongwrongwrong", // rejected
		testAnthropicKey,
		"", // budget default 90
		testTGToken,
		"", // confirm chat
		testHirifyKey,
		"",  // build search.json: yes
		"1", // feed 1
		"",  // write: yes
		"jobs.friend.dev",
		"", // https profile yes
		"", // admin user default
		"Europe/Paris",
	}, "\n") + "\n"
	var out bytes.Buffer
	s, err := Open(Options{Dir: dir, API: api, In: strings.NewReader(answers), Out: &out})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Run(context.Background(), nil); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	assertNoSecrets(t, out.String())
	env, _, _ := LoadEnv(filepath.Join(dir, ".env"), "")
	checks := map[string]string{
		"ANTHROPIC_API_KEY":  testAnthropicKey,
		"AI_BUDGET_USD":      "90",
		"TELEGRAM_BOT_TOKEN": testTGToken,
		"TELEGRAM_CHAT_ID":   "777",
		"HIRIFY_KEY":         testHirifyKey,
		"PUBLIC_BASE_URL":    "https://jobs.friend.dev",
		"CADDY_DOMAIN":       "jobs.friend.dev",
		"COMPOSE_PROFILES":   "https",
		"ADMIN_USER":         "admin",
		"USER_TIMEZONE":      "Europe/Paris",
	}
	for k, want := range checks {
		if got := env.Value(k); got != want {
			t.Errorf("%s = %q, want %q", k, Display(k, got), Display(k, want))
		}
	}
	if !strings.Contains(out.String(), "вакансий за месяц: 100") || !strings.Contains(out.String(), "вакансий за неделю: 25") {
		t.Errorf("preview totals missing:\n%s", out.String())
	}
	c, err := syncer.LoadSearchConfig(filepath.Join(dir, "config/search.json"))
	if err != nil || c.FeedID != 11 || c.Filters["skills"] != "go" || c.Filters["excluded_grade"] != "junior" ||
		c.Filters["exclude_nice_to_have"] != "false" || len(c.Filters) != 3 {
		t.Fatalf("search.json: %+v %v", c, err)
	}
	if len(f.sent) != 1 || f.sent[0] != "✅ jobpilot подключён" {
		t.Errorf("sent = %v", f.sent)
	}

	// Second run: Enter keeps everything.
	out.Reset()
	keep := strings.Repeat("\n", 12)
	s2, _ := Open(Options{Dir: dir, API: api, In: strings.NewReader(keep), Out: &out})
	if err := s2.Run(context.Background(), nil); err != nil {
		t.Fatalf("rerun: %v\n%s", err, out.String())
	}
	env2, _, _ := LoadEnv(filepath.Join(dir, ".env"), "")
	if string(env2.Bytes()) != string(env.Bytes()) {
		t.Errorf("keep-all run changed .env:\n%s\n---\n%s", env.Bytes(), env2.Bytes())
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
