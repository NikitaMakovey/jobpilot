package telegram

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestScoreLine(t *testing.T) {
	tests := []struct {
		score int
		want  string
	}{
		{78, "🟡 <b>78%</b> ▰▰▰▰▰▰▰▰▱▱"},
		{80, "🟢 <b>80%</b> ▰▰▰▰▰▰▰▰▱▱"},
		{100, "🟢 <b>100%</b> ▰▰▰▰▰▰▰▰▰▰"},
		{45, "🟠 <b>45%</b> ▰▰▰▰▰▱▱▱▱▱"}, // 4.5 rounds half away from zero
		{0, "🔴 <b>0%</b> ▱▱▱▱▱▱▱▱▱▱"},
		{130, "🟢 <b>100%</b> ▰▰▰▰▰▰▰▰▰▰"},
	}
	for _, tt := range tests {
		if got := scoreLine(tt.score); got != tt.want {
			t.Errorf("scoreLine(%d) = %q, want %q", tt.score, got, tt.want)
		}
	}
}

func TestParseCallback(t *testing.T) {
	tests := []struct {
		in     string
		action string
		id     int64
		ok     bool
	}{
		{"prep:12", "prep", 12, true},
		{"defer:7", "defer", 7, true},
		{"acc:99", "acc", 99, true},
		{"noop", "noop", 0, true},
		{"prep:", "", 0, false},
		{"prep:-1", "", 0, false},
		{"prep:1x", "", 0, false},
		{"prep:012", "", 0, false},
		{"", "", 0, false},
	}
	for _, tt := range tests {
		a, id, ok := parseCallback(tt.in)
		if a != tt.action || id != tt.id || ok != tt.ok {
			t.Errorf("parseCallback(%q) = %q,%d,%v want %q,%d,%v", tt.in, a, id, ok, tt.action, tt.id, tt.ok)
		}
	}
}

func TestParseCommand(t *testing.T) {
	tests := []struct {
		in, cmd, args string
		ok            bool
	}{
		{"/stats", "stats", "", true},
		{"/applied@JobBot 42", "applied", "42", true},
		{"  /Queue  ", "queue", "", true},
		{"hello", "", "", false},
		{"/", "", "", false},
	}
	for _, tt := range tests {
		c, a, ok := parseCommand(tt.in)
		if c != tt.cmd || a != tt.args || ok != tt.ok {
			t.Errorf("parseCommand(%q) = %q,%q,%v", tt.in, c, a, ok)
		}
	}
}

func TestParseID(t *testing.T) {
	for in, want := range map[string]int64{"42": 42, " #7 ": 7, "0": 0, "x": 0, "": 0} {
		got, ok := parseID(in)
		if got != want || ok != (want > 0) {
			t.Errorf("parseID(%q) = %d,%v", in, got, ok)
		}
	}
}

func TestTruncRunes(t *testing.T) {
	tests := []struct {
		in   string
		n    int
		want string
	}{
		{"привет", 10, "привет"},
		{"привет мир", 7, "привет…"},
		{"abc", 1, "…"},
		{"abc", 0, ""},
	}
	for _, tt := range tests {
		if got := truncRunes(tt.in, tt.n); got != tt.want {
			t.Errorf("truncRunes(%q,%d) = %q want %q", tt.in, tt.n, got, tt.want)
		}
	}
}

func TestFormatSalary(t *testing.T) {
	tests := []struct {
		raw, want string
	}{
		{`null`, ""},
		{``, ""},
		{`"от 5000 $"`, "от 5000 $"},
		{`{"from":5000,"to":7000,"currency":"usd","period":"month"}`, "5 000–7 000 USD/month"},
		{`{"min":120000,"currency":"EUR"}`, "от 120 000 EUR"},
		{`{"max":9000}`, "до 9 000"},
		{`{"text":"competitive"}`, "competitive"},
		{`{"foo":1}`, ""},
	}
	for _, tt := range tests {
		if got := formatSalary(json.RawMessage(tt.raw)); got != tt.want {
			t.Errorf("formatSalary(%s) = %q want %q", tt.raw, got, tt.want)
		}
	}
}

func TestVacancyInfo(t *testing.T) {
	details := `{"remote_type":"europe","work_format":["remote","hybrid"],"english_level":"b2",
		"regions":[{"code":"netherlands","name":"Нидерланды","name_en":"Netherlands"}],"cities":["amsterdam"],
		"salary":null,"salary_stats":{"primary":{"period":"year","median_usd":140004}}}`
	v := parseInfo([]byte(details), nil)
	if got, want := v.location(), "удалённо/гибрид · Европа · Нидерланды, Amsterdam · EN B2"; got != want {
		t.Errorf("location = %q want %q", got, want)
	}
	if got, want := v.salary(), "не указана (медиана рынка ≈ $140 004/год)"; got != want {
		t.Errorf("salary = %q want %q", got, want)
	}
	// Falls back to the card when details are missing.
	c := parseInfo(nil, []byte(`{"remote_type":"global","work_format":["remote"]}`))
	if got := c.location(); got != "удалённо · весь мир" {
		t.Errorf("card location = %q", got)
	}
}

func TestRenderCardEscapesAndFits(t *testing.T) {
	pub := time.Date(2026, 12, 9, 11, 33, 0, 0, time.UTC)
	d := cardData{
		Title:       "Go <Senior> & AI",
		Company:     "A&B",
		URL:         "https://hirify.me/jobs/1?a=1&b=2",
		PublishedAt: &pub,
		Score:       78,
		Verdict:     "fit <b>",
		Summary:     "ok",
		Pros:        []string{"<script>"},
		Zone:        time.FixedZone("Etc/Example", 1*3600),
	}
	s := renderCard(d)
	for _, want := range []string{"🟡 <b>78%</b>", "<b>Go &lt;Senior&gt; &amp; AI</b>", "🏢 A&amp;B",
		`href="https://hirify.me/jobs/1?a=1&amp;b=2"`, "09.12.2026 12:33 (Etc/Example)", "<i>fit &lt;b&gt;</i>", "• &lt;script&gt;"} {
		if !strings.Contains(s, want) {
			t.Errorf("card missing %q:\n%s", want, s)
		}
	}
	// No zone configured: UTC.
	d.Zone = nil
	if s := renderCard(d); !strings.Contains(s, "09.12.2026 11:33 (UTC)") {
		t.Errorf("card without zone should show UTC:\n%s", s)
	}
	// Huge content is shrunk below the Telegram limit.
	long := strings.Repeat("очень длинный текст ", 400)
	var many []string
	for i := 0; i < 30; i++ {
		many = append(many, long)
	}
	d = cardData{Title: "T", Score: 61, Summary: long, Pros: many, Cons: many, Nuances: many, Breakers: many}
	if n := runeLen(renderCard(d)); n > MaxMessageRunes {
		t.Fatalf("card is %d runes, limit %d", n, MaxMessageRunes)
	}
}

func TestFormatContacts(t *testing.T) {
	raw := `{"vacancy_id":1,"contacts":[{"type":"email","value":"hr@acme.io"},{"type":"telegram","value":"@acme_hr"}],
		"apply_url":"https://acme.io/jobs?x=1&y=2","note":"<b>hi</b>","empty":"","quota":{"remaining":3}}`
	got := formatContacts(json.RawMessage(raw))
	for _, want := range []string{
		`<a href="mailto:hr@acme.io">hr@acme.io</a>`,
		`<a href="https://t.me/acme_hr">@acme_hr</a>`,
		`Apply url: <a href="https://acme.io/jobs?x=1&amp;y=2">`,
		`Note: &lt;b&gt;hi&lt;/b&gt;`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("contacts missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "remaining") || strings.Contains(got, "Vacancy id") {
		t.Errorf("contacts should skip meta keys:\n%s", got)
	}
	if formatContacts(nil) != "" || formatContacts(json.RawMessage("null")) != "" {
		t.Error("empty contacts should render empty")
	}
}

func TestSplitMessage(t *testing.T) {
	var lines []string
	for i := 0; i < 500; i++ {
		lines = append(lines, "<b>строка</b> номер "+strings.Repeat("x", 20))
	}
	chunks := splitMessage(strings.Join(lines, "\n"), 1000)
	if len(chunks) < 2 {
		t.Fatalf("expected several chunks, got %d", len(chunks))
	}
	total := 0
	for _, c := range chunks {
		if runeLen(c) > 1000 {
			t.Errorf("chunk too long: %d", runeLen(c))
		}
		if strings.Count(c, "<b>") != strings.Count(c, "</b>") {
			t.Errorf("chunk split inside a tag")
		}
		total += len(strings.Split(c, "\n"))
	}
	if total != 500 {
		t.Errorf("lines lost: %d", total)
	}
	if got := splitMessage("short", 10); len(got) != 1 || got[0] != "short" {
		t.Errorf("short message split: %v", got)
	}
}

func TestPublicCVURL(t *testing.T) {
	if got := publicCVURL("https://jobs.example.com/", "tok", "CV.pdf"); got != "https://jobs.example.com/cv/tok/CV.pdf" {
		t.Errorf("got %q", got)
	}
	if publicCVURL("", "tok", "CV.pdf") != "" {
		t.Error("empty base must give empty link")
	}
}

func TestHTMLToPlain(t *testing.T) {
	if got := htmlToPlain(`<b>a &amp; b</b> <a href="x">link</a>`); got != "a & b link" {
		t.Errorf("got %q", got)
	}
}

func TestCVFilenameFromPDFPath(t *testing.T) {
	s := New(nil, nil, nil, Config{}, nil)
	for in, want := range map[string]string{
		"cv/7/v2/Alex_Example_CV.pdf": "Alex_Example_CV.pdf",
		`cv\7\v2\Jane_Doe_CV.PDF`:     "Jane_Doe_CV.PDF",
		"cv/7/v2/broken":              FallbackCVFilename,
		"":                            FallbackCVFilename,
	} {
		if got := s.cvFilename(in); got != want {
			t.Errorf("cvFilename(%q) = %q, want %q", in, got, want)
		}
	}
	if s.cfg.Location != time.UTC {
		t.Errorf("default location = %v, want UTC", s.cfg.Location)
	}
}
