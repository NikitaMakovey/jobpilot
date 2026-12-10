package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"jobpilot/internal/syncer"
)

const exampleEnv = `# header comment
POSTGRES_USER=jobpilot
POSTGRES_PASSWORD=change-me-openssl-rand-hex-24

############################ Claude ############################
ANTHROPIC_API_KEY=
# Hard cap (USD).
AI_BUDGET_USD=90

############################ Telegram ############################
# Bot token from @BotFather.
TELEGRAM_BOT_TOKEN=
# Your personal chat id.
TELEGRAM_CHAT_ID=0
# Enable the HTTPS proxy: uncomment.
# COMPOSE_PROFILES=https
`

func TestMask(t *testing.T) {
	cases := map[string]string{
		"":                       "",
		"abc":                    "****",
		"12345678":               "****",
		"sk-ant-api03-abcdefXYZ": "****fXYZ",
		"123456:AAAbbbccc_dd-ee": "****d-ee",
	}
	for in, want := range cases {
		if got := Mask(in); got != want {
			t.Errorf("Mask(%q) = %q, want %q", in, got, want)
		}
	}
	if got := Redact("Get https://x/bot123456:SECRETSECRET/getMe: boom", "123456:SECRETSECRET"); strings.Contains(got, "SECRETSECRET") {
		t.Errorf("Redact leaked: %s", got)
	}
	if got := MaskURL("postgres://u:supersecretpw@127.0.0.1:5432/db?sslmode=disable"); got != "postgres://u:****etpw@127.0.0.1:5432/db?sslmode=disable" {
		t.Errorf("MaskURL = %s", got)
	}
}

func TestEnvRoundTripUnchanged(t *testing.T) {
	in := "# c\r\nA=1\n\nexport B='x y' # tail\nC=\"q\\\"uote\"\nbroken line\n"
	f := ParseEnv(in)
	want := strings.ReplaceAll(in, "\r\n", "\n")
	if got := string(f.Bytes()); got != want {
		t.Fatalf("round trip changed file:\n%q\n%q", got, want)
	}
	if f.Value("B") != "x y" || f.Value("C") != `q"uote` || f.Value("A") != "1" {
		t.Fatalf("values: A=%q B=%q C=%q", f.Value("A"), f.Value("B"), f.Value("C"))
	}
}

func TestEnvSet(t *testing.T) {
	f := ParseEnv(exampleEnv)
	f.example = ParseEnv(exampleEnv).lines
	f.Set("ANTHROPIC_API_KEY", "sk-ant-1")
	f.Set("COMPOSE_PROFILES", "https") // uncomments in place
	f.Set("UNKNOWN", "v")              // appended
	out := string(f.Bytes())
	if !strings.Contains(out, "\nANTHROPIC_API_KEY=sk-ant-1\n# Hard cap") {
		t.Errorf("in-place set failed:\n%s", out)
	}
	if strings.Contains(out, "# COMPOSE_PROFILES") || !strings.Contains(out, "COMPOSE_PROFILES=https\n") {
		t.Errorf("commented key not uncommented:\n%s", out)
	}
	if !strings.HasSuffix(out, "UNKNOWN=v\n") {
		t.Errorf("unknown key not appended:\n%s", out)
	}

	// A key missing from .env goes after its predecessor in .env.example, with its comment.
	g := ParseEnv("POSTGRES_USER=jobpilot\nANTHROPIC_API_KEY=k\nTELEGRAM_BOT_TOKEN=t\nCUSTOM=1\n")
	g.example = ParseEnv(exampleEnv).lines
	g.Set("TELEGRAM_CHAT_ID", "42")
	g.Set("AI_BUDGET_USD", "50")
	want := "POSTGRES_USER=jobpilot\nANTHROPIC_API_KEY=k\n# Hard cap (USD).\nAI_BUDGET_USD=50\nTELEGRAM_BOT_TOKEN=t\n# Your personal chat id.\nTELEGRAM_CHAT_ID=42\nCUSTOM=1\n"
	if got := string(g.Bytes()); got != want {
		t.Errorf("insert:\n%s\nwant:\n%s", got, want)
	}
}

func TestQuoteRoundTrip(t *testing.T) {
	for _, v := range []string{"", "plain", "a b", "with$dollar", `it's "x"`, "1234:AA_bb-cc", "postgres://u:p@h:5432/d?sslmode=disable", "#hash"} {
		f := ParseEnv("")
		f.Set("K", v)
		g := ParseEnv(string(f.Bytes()))
		if got := g.Value("K"); got != v {
			t.Errorf("round trip %q -> %q (line %q)", v, got, strings.TrimSpace(string(f.Bytes())))
		}
	}
}

func TestParseKV(t *testing.T) {
	in := "\ufeff# creds\r\nexport ANTHROPIC_API_KEY=\"sk-ant-x\"\r\nTELEGRAM_BOT_TOKEN='1:abc'\n\nthis is junk with secret\nHIRIFY_KEY=hk # comment\nHIRIFY_KEY=hk2\nBAD=\"open\n"
	kvs, errs, err := ParseKV(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	want := []KV{{"ANTHROPIC_API_KEY", "sk-ant-x"}, {"TELEGRAM_BOT_TOKEN", "1:abc"}, {"HIRIFY_KEY", "hk2"}}
	if len(kvs) != len(want) {
		t.Fatalf("kvs = %v", kvs)
	}
	for i := range want {
		if kvs[i] != want[i] {
			t.Errorf("kv[%d] = %v, want %v", i, kvs[i], want[i])
		}
	}
	if len(errs) != 2 || errs[0].Line != 5 || errs[1].Line != 8 {
		t.Fatalf("errs = %v", errs)
	}
	for _, e := range errs {
		if strings.Contains(e.Error(), "secret") || strings.Contains(e.Error(), "open") {
			t.Errorf("line error leaks content: %v", e)
		}
	}
}

func TestLoadWriteGitignore(t *testing.T) {
	dir := t.TempDir()
	ex := filepath.Join(dir, ".env.example")
	if err := os.WriteFile(ex, []byte(exampleEnv), 0o644); err != nil {
		t.Fatal(err)
	}
	f, created, err := LoadEnv(filepath.Join(dir, ".env"), ex)
	if err != nil || !created {
		t.Fatalf("LoadEnv: %v created=%v", err, created)
	}
	f.Set("ANTHROPIC_API_KEY", "sk-ant-1")
	p := filepath.Join(dir, ".env")
	if err := f.Write(p); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(p)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v err=%v", st.Mode(), err)
	}
	f2, created, _ := LoadEnv(p, ex)
	if created || f2.Value("ANTHROPIC_API_KEY") != "sk-ant-1" || f2.Value("POSTGRES_USER") != "jobpilot" {
		t.Fatalf("reload failed")
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("bin/"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{true, false} {
		changed, err := EnsureGitignored(dir, ".env")
		if err != nil || changed != want {
			t.Fatalf("EnsureGitignored #%d = %v, %v", i, changed, err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(dir, ".gitignore"))
	if string(b) != "bin/\n.env\n" {
		t.Fatalf(".gitignore = %q", b)
	}
}

func TestCriteriaToFilters(t *testing.T) {
	crit := map[string]any{
		"skills":               []any{"go", "kubernetes"},
		"grade":                []any{},
		"search":               nil,
		"excluded_grade":       []any{"junior", "middle"},
		"exclude_nice_to_have": false,
		"show_no_salary":       false,
		"sort_by":              "more_money",
		"period":               "week",
		"page":                 float64(2),
		"only_direct_contact":  true,
		"salary_from":          float64(5000),
		"my_location":          "",
		"nested":               map[string]any{"x": 1},
	}
	got := CriteriaToFilters(crit)
	want := map[string]string{"skills": "go,kubernetes", "excluded_grade": "junior,middle", "only_direct_contact": "true",
		"salary_from": "5000", "exclude_nice_to_have": "false", "show_no_salary": "false"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if r := ReservedCriteria(crit); strings.Join(r, ",") != "page,period,sort_by" {
		t.Errorf("reserved = %v", r)
	}
}

func TestBuildSearchConfig(t *testing.T) {
	feed := Feed{ID: 7, Name: "Go", Criteria: map[string]any{"skills": []any{"go"}}}
	old := []byte(`{"feed_id":1,"filters":{"skills":"x"},"periodic_period":"three_days","init_period":"week","init_lookback_days":5}`)
	b, err := BuildSearchConfig(feed, old, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	c, err := syncer.ParseSearchConfig(b)
	if err != nil {
		t.Fatal(err)
	}
	if c.FeedID != 7 || c.Filters["skills"] != "go" || c.PeriodicPeriod != "three_days" || c.InitPeriod != "week" || c.InitLookbackDays != 5 {
		t.Fatalf("config = %+v", c)
	}
	// A broken old file falls back to defaults.
	b, err = BuildSearchConfig(feed, []byte(`{"init_period":"year"}`), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if c, err := syncer.ParseSearchConfig(b); err != nil || c.InitPeriod != "month" {
		t.Fatalf("fallback: %+v %v", c, err)
	}
}

func TestParseKVRejectsBareSecrets(t *testing.T) {
	in := "Qx7Lk2mPz9Rt4Wv8Yb1Nc3==\nlower_key=x\nGOOD_KEY=abc==\n"
	kvs, errs, err := ParseKV(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(kvs) != 1 || kvs[0] != (KV{"GOOD_KEY", "abc=="}) {
		t.Fatalf("kvs = %v", kvs)
	}
	if len(errs) != 2 || errs[0].Line != 1 || errs[1].Line != 2 {
		t.Fatalf("errs = %v", errs)
	}
	for _, e := range errs {
		if strings.Contains(e.Error(), "Qx7Lk") {
			t.Errorf("line error leaks content: %v", e)
		}
	}
}

func TestGitignoreCovers(t *testing.T) {
	gi := "# secrets\n.env\n.env.*\n!.env.example\n*creds*.env\nresources/private/\nconfig/search.json\n"
	for name, want := range map[string]bool{
		".env": true, ".env.server": true, ".env.my-vps": true, ".env.example": false,
		"creds.env": true, "my-creds.env": true, "keys.env": false,
		"resources/private/master_cv.md": true, "resources/private": false,
		"config/search.json": true, "config/search.example.json": false, "sub/.env": true,
	} {
		if got := gitignoreCovers(gi, name); got != want {
			t.Errorf("covers(%q) = %v, want %v", name, got, want)
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(gi), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, err := EnsureGitignored(dir, ".env.server"); err != nil || changed {
		t.Fatalf("EnsureGitignored(.env.server) = %v, %v; .env.* already covers it", changed, err)
	}
}
