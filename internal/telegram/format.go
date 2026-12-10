package telegram

import (
	"encoding/json"
	"fmt"
	"html"
	"math"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Telegram limits (characters after entity parsing; we measure the raw HTML, which is stricter).
const (
	MaxMessageRunes = 4096
	MaxCaptionRunes = 1024
)

// FallbackCVFilename is used when cv_versions.pdf_path has no .pdf base name (should not
// happen: the CV editor stores cvrender.Document.FileName(), e.g. "Alex_Example_CV.pdf").
const FallbackCVFilename = "CV.pdf"

// zoneOrUTC returns loc, or UTC when it is nil.
func zoneOrUTC(loc *time.Location) *time.Location {
	if loc == nil {
		return time.UTC
	}
	return loc
}

// esc escapes text for Telegram HTML parse mode.
func esc(s string) string { return html.EscapeString(s) }

func truncRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	if n == 1 {
		return "…"
	}
	return strings.TrimRight(string(r[:n-1]), " \n\t") + "…"
}

var tagRe = regexp.MustCompile(`<[^>]*>`)

// htmlToPlain strips tags and unescapes entities (fallback when HTML can't be sent).
func htmlToPlain(s string) string { return html.UnescapeString(tagRe.ReplaceAllString(s, "")) }

func runeLen(s string) int { return utf8.RuneCountInString(s) }

// scoreLine renders "🟢 <b>78%</b> ▰▰▰▰▰▰▰▰▱▱".
func scoreLine(score int) string {
	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}
	emoji := "🔴"
	switch {
	case score >= 80:
		emoji = "🟢"
	case score >= 60:
		emoji = "🟡"
	case score >= 40:
		emoji = "🟠"
	}
	filled := int(math.Round(float64(score) / 10))
	return fmt.Sprintf("%s <b>%d%%</b> %s%s", emoji, score, strings.Repeat("▰", filled), strings.Repeat("▱", 10-filled))
}

// vacancyInfo is the subset of the Hirify vacancy/card JSON the card shows.
type vacancyInfo struct {
	RemoteType   string          `json:"remote_type"`
	WorkFormat   []string        `json:"work_format"`
	WorkType     string          `json:"work_type"`
	EnglishLevel string          `json:"english_level"`
	Grades       []string        `json:"grades"`
	Regions      []namedJSON     `json:"regions"`
	Cities       []string        `json:"cities"`
	Salary       json.RawMessage `json:"salary"`
	SalaryStats  json.RawMessage `json:"salary_stats"`
}

type namedJSON struct {
	Code   string `json:"code"`
	Name   string `json:"name"`
	NameEn string `json:"name_en"`
}

var workFormatRU = map[string]string{"remote": "удалённо", "office": "офис", "hybrid": "гибрид", "relocation": "релокация"}
var remoteTypeRU = map[string]string{"global": "весь мир", "europe": "Европа", "country": "в пределах страны", "region": "регион", "cis": "СНГ", "usa": "США"}

func parseInfo(details, card []byte) vacancyInfo {
	var v vacancyInfo
	if len(details) > 0 && string(details) != "null" {
		_ = json.Unmarshal(details, &v)
	}
	if v.RemoteType == "" && len(v.WorkFormat) == 0 && len(card) > 0 {
		var c vacancyInfo
		if json.Unmarshal(card, &c) == nil {
			c.SalaryStats = v.SalaryStats
			v = c
		}
	}
	return v
}

func (v vacancyInfo) location() string {
	var parts []string
	var wf []string
	for _, f := range v.WorkFormat {
		if ru, ok := workFormatRU[f]; ok {
			wf = append(wf, ru)
		} else if f != "" {
			wf = append(wf, f)
		}
	}
	if len(wf) > 0 {
		parts = append(parts, strings.Join(wf, "/"))
	}
	if v.RemoteType != "" {
		if ru, ok := remoteTypeRU[v.RemoteType]; ok {
			parts = append(parts, ru)
		} else {
			parts = append(parts, v.RemoteType)
		}
	}
	var places []string
	for _, r := range v.Regions {
		if r.Name != "" {
			places = append(places, r.Name)
		} else if r.NameEn != "" {
			places = append(places, r.NameEn)
		}
	}
	for _, c := range v.Cities {
		if c != "" {
			places = append(places, capitalize(c))
		}
	}
	if len(places) > 6 {
		places = append(places[:6], "…")
	}
	if len(places) > 0 {
		parts = append(parts, strings.Join(places, ", "))
	}
	if v.EnglishLevel != "" {
		parts = append(parts, "EN "+strings.ToUpper(v.EnglishLevel))
	}
	return strings.Join(parts, " · ")
}

// salary renders the salary field whatever its shape; falls back to the market median.
func (v vacancyInfo) salary() string {
	if s := formatSalary(v.Salary); s != "" {
		return s
	}
	var st struct {
		Primary *struct {
			Period    string   `json:"period"`
			MedianUSD *float64 `json:"median_usd"`
		} `json:"primary"`
	}
	if len(v.SalaryStats) > 0 && json.Unmarshal(v.SalaryStats, &st) == nil && st.Primary != nil && st.Primary.MedianUSD != nil {
		period := "год"
		if st.Primary.Period == "month" {
			period = "мес"
		}
		return fmt.Sprintf("не указана (медиана рынка ≈ $%s/%s)", groupThousands(*st.Primary.MedianUSD), period)
	}
	return ""
}

func groupThousands(f float64) string {
	n := int64(math.Round(f))
	s := fmt.Sprint(n)
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func formatSalary(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return strings.TrimSpace(string(raw))
	}
	num := func(keys ...string) string {
		for _, k := range keys {
			switch x := m[k].(type) {
			case float64:
				if x > 0 {
					return groupThousands(x)
				}
			case string:
				if x != "" {
					return x
				}
			}
		}
		return ""
	}
	str := func(keys ...string) string {
		for _, k := range keys {
			if x, ok := m[k].(string); ok && x != "" {
				return x
			}
		}
		return ""
	}
	if t := str("text", "display", "formatted"); t != "" {
		return t
	}
	from, to := num("from", "min", "salary_from"), num("to", "max", "salary_to")
	var r string
	switch {
	case from != "" && to != "":
		r = from + "–" + to
	case from != "":
		r = "от " + from
	case to != "":
		r = "до " + to
	default:
		return ""
	}
	if c := str("currency", "currency_code"); c != "" {
		r += " " + strings.ToUpper(c)
	}
	if p := str("period", "per"); p != "" {
		r += "/" + p
	}
	return r
}

// cardData is everything rendered into a vacancy card.
type cardData struct {
	Title, Company, URL string
	PublishedAt         *time.Time
	Info                vacancyInfo
	Score               int
	Verdict, Summary    string
	Pros, Cons          []string
	Nuances, Breakers   []string
	Zone                *time.Location // display time zone (USER_TIMEZONE); nil = UTC
}

func bullets(items []string, max, maxRunes int) string {
	var b strings.Builder
	for i, it := range items {
		if i >= max {
			fmt.Fprintf(&b, "• … ещё %d\n", len(items)-max)
			break
		}
		it = strings.TrimSpace(it)
		if it == "" {
			continue
		}
		b.WriteString("• " + esc(truncRunes(it, maxRunes)) + "\n")
	}
	return b.String()
}

// renderCard builds the card HTML, shrinking long parts until it fits MaxMessageRunes.
func renderCard(d cardData) string {
	type lim struct{ summary, bullets, bulletRunes int }
	for _, l := range []lim{{1500, 6, 400}, {800, 5, 250}, {400, 3, 160}, {200, 2, 100}, {100, 1, 60}} {
		s := renderCardWith(d, l.summary, l.bullets, l.bulletRunes)
		if runeLen(s) <= MaxMessageRunes {
			return s
		}
	}
	return truncRunes(htmlToPlain(renderCardWith(d, 100, 1, 60)), MaxMessageRunes) // pathological: titles of kilobytes
}

func renderCardWith(d cardData, summaryRunes, maxBullets, bulletRunes int) string {
	var b strings.Builder
	b.WriteString(scoreLine(d.Score) + "\n")
	b.WriteString("<b>" + esc(truncRunes(d.Title, 300)) + "</b>\n")
	if d.Company != "" {
		b.WriteString("🏢 " + esc(truncRunes(d.Company, 200)) + "\n")
	}
	if loc := d.Info.location(); loc != "" {
		b.WriteString("📍 " + esc(truncRunes(loc, 400)) + "\n")
	}
	if sal := d.Info.salary(); sal != "" {
		b.WriteString("💰 " + esc(truncRunes(sal, 200)) + "\n")
	}
	if d.PublishedAt != nil && !d.PublishedAt.IsZero() {
		zone := zoneOrUTC(d.Zone)
		b.WriteString("🗓 Опубликовано: " + d.PublishedAt.In(zone).Format("02.01.2006 15:04") + " (" + esc(zone.String()) + ")\n")
	}
	if d.URL != "" {
		b.WriteString(`🔗 <a href="` + esc(d.URL) + `">Открыть на Hirify</a>` + "\n")
	}
	if v := strings.TrimSpace(d.Verdict); v != "" {
		b.WriteString("\n<b>Вердикт:</b> <i>" + esc(truncRunes(v, 300)) + "</i>\n")
	}
	if s := strings.TrimSpace(d.Summary); s != "" {
		b.WriteString(esc(truncRunes(s, summaryRunes)) + "\n")
	}
	sections := []struct {
		title string
		items []string
	}{
		{"✅ <b>Плюсы</b>", d.Pros},
		{"⚠️ <b>Минусы</b>", d.Cons},
		{"🔍 <b>Нюансы</b>", d.Nuances},
		{"⛔ <b>Стоп-факторы</b>", d.Breakers},
	}
	for _, s := range sections {
		if bl := bullets(s.items, maxBullets, bulletRunes); bl != "" {
			b.WriteString("\n" + s.title + "\n" + bl)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

var (
	emailRe = regexp.MustCompile(`^[^\s@<>]+@[^\s@<>]+\.[^\s@<>]+$`)
	urlRe   = regexp.MustCompile(`^https?://\S+$`)
	tgRe    = regexp.MustCompile(`^@[A-Za-z0-9_]{4,}$`)
)

// formatContacts renders a Hirify reveal payload (shape not fixed by the API: passthrough)
// as HTML lines: emails become mailto links, URLs links, @handles t.me links.
func formatContacts(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return esc(truncRunes(string(raw), 1500))
	}
	var lines []string
	walkContacts("", v, &lines)
	if len(lines) > 40 {
		lines = append(lines[:40], "…")
	}
	return strings.Join(lines, "\n")
}

func humanKey(k string) string {
	k = strings.ReplaceAll(k, "_", " ")
	k = strings.TrimSpace(k)
	return capitalize(k)
}

func capitalize(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	return strings.ToUpper(string(r)) + s[n:]
}

func linkify(s string) string {
	s = strings.TrimSpace(s)
	switch {
	case emailRe.MatchString(s):
		return `<a href="mailto:` + esc(s) + `">` + esc(s) + `</a>`
	case urlRe.MatchString(s):
		return `<a href="` + esc(s) + `">` + esc(truncRunes(s, 120)) + `</a>`
	case tgRe.MatchString(s):
		return `<a href="https://t.me/` + esc(s[1:]) + `">` + esc(s) + `</a>`
	}
	return esc(truncRunes(s, 600))
}

var skipContactKeys = map[string]bool{"vacancy_id": true, "id": true, "quota": true, "meta": true, "charged": true, "slug": true}

func walkContacts(key string, v any, out *[]string) {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if skipContactKeys[k] {
				continue
			}
			walkContacts(k, x[k], out)
		}
	case []any:
		for _, it := range x {
			walkContacts(key, it, out)
		}
	case string:
		if strings.TrimSpace(x) == "" {
			return
		}
		label := humanKey(key)
		if label != "" {
			*out = append(*out, "• "+esc(label)+": "+linkify(x))
		} else {
			*out = append(*out, "• "+linkify(x))
		}
	case float64:
		if label := humanKey(key); label != "" {
			*out = append(*out, "• "+esc(label)+": "+fmt.Sprint(x))
		}
	}
}

// splitMessage splits HTML made of self-contained lines into chunks of at most max runes.
func splitMessage(s string, max int) []string {
	if runeLen(s) <= max {
		return []string{s}
	}
	var chunks []string
	var cur strings.Builder
	for _, line := range strings.Split(s, "\n") {
		if runeLen(line) > max {
			line = truncRunes(htmlToPlain(line), max)
		}
		if cur.Len() > 0 && runeLen(cur.String())+1+runeLen(line) > max {
			chunks = append(chunks, cur.String())
			cur.Reset()
		}
		if cur.Len() > 0 {
			cur.WriteByte('\n')
		}
		cur.WriteString(line)
	}
	if cur.Len() > 0 {
		chunks = append(chunks, cur.String())
	}
	return chunks
}

// parseCallback splits "action:id".
func parseCallback(data string) (action string, id int64, ok bool) {
	a, rest, found := strings.Cut(data, ":")
	if !found || a == "" {
		return a, 0, a == "noop"
	}
	var n int64
	if _, err := fmt.Sscan(rest, &n); err != nil || n <= 0 || fmt.Sprint(n) != rest {
		return "", 0, false
	}
	return a, n, true
}

// parseCommand returns ("stats", "args") for "/stats@MyBot args"; ok=false if not a command.
func parseCommand(text string) (cmd, args string, ok bool) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") {
		return "", "", false
	}
	head, rest, _ := strings.Cut(text[1:], " ")
	head, _, _ = strings.Cut(head, "@")
	if head == "" {
		return "", "", false
	}
	return strings.ToLower(head), strings.TrimSpace(rest), true
}

func publicCVURL(base, token, filename string) string {
	if base == "" || token == "" {
		return ""
	}
	return strings.TrimRight(base, "/") + "/cv/" + token + "/" + filename
}

func money(f float64) string { return fmt.Sprintf("$%.2f", f) }

// cvFilename is the file name the web service serves for a CV: the base name of
// cv_versions.pdf_path (web returns 404 for any other name), which the CV editor derives from
// the CV's name. Falls back to FallbackCVFilename.
func (s *Service) cvFilename(pdfPath string) string {
	if base := path.Base(strings.ReplaceAll(pdfPath, "\\", "/")); strings.HasSuffix(strings.ToLower(base), ".pdf") {
		return base
	}
	return FallbackCVFilename
}
