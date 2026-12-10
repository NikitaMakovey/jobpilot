package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// Status of one readiness item.
type Status int

const (
	StatusOK Status = iota
	StatusWarn
	StatusFail
	StatusSkip
)

func (s Status) Icon() string {
	switch s {
	case StatusOK:
		return "✅"
	case StatusWarn:
		return "⚠️ "
	case StatusFail:
		return "❌"
	}
	return "➖"
}

// Item is one row of the readiness table.
type Item struct {
	Name   string // env key or file
	Value  string // already masked
	Status Status
	Note   string
	File   bool // a file/resource row rather than a credential
}

var telegramTokenRe = regexp.MustCompile(`^[0-9]{5,}:[A-Za-z0-9_-]{30,}$`)

// ---- single-key validators (shared by all modes) ----

func (s *Session) validateAnthropic(ctx context.Context, key string) (string, []string, error) {
	if !strings.HasPrefix(key, "sk-") {
		return "", nil, fmt.Errorf("не похоже на ключ Anthropic (должен начинаться с sk-ant-): %w", ErrUnauthorized)
	}
	info, err := s.opt.API.AnthropicCheck(ctx, key)
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("ключ работает, доступно моделей: %d", len(info.Models)), info.Models, nil
}

func (s *Session) validateTelegramToken(ctx context.Context, token string) (TGUser, error) {
	if !telegramTokenRe.MatchString(token) {
		return TGUser{}, fmt.Errorf("формат токена 123456789:AA...: %w", ErrUnauthorized)
	}
	return s.opt.API.TelegramMe(ctx, token)
}

func (s *Session) hirifyBase() string {
	if v := s.env.Value("HIRIFY_BASE_URL"); v != "" {
		return v
	}
	return DefaultHirifyURL
}

// checkHirifyBase allows only https (plain http only for a local test server).
func checkHirifyBase(base string) error {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return errors.New("HIRIFY_BASE_URL: не URL")
	}
	if u.Scheme == "https" || (u.Scheme == "http" && isLocalHost(u.Hostname())) {
		return nil
	}
	return errors.New("HIRIFY_BASE_URL должен начинаться с https://")
}

// validateHirify checks the key format locally before it leaves the machine: a pasted
// Anthropic key or Telegram token must never be sent to a third-party host.
func (s *Session) validateHirify(ctx context.Context, key string) (string, error) {
	switch {
	case strings.HasPrefix(key, "sk-"):
		return "", fmt.Errorf("это похоже на ключ Anthropic (sk-...), а не Hirify — не отправляю: %w", ErrUnauthorized)
	case telegramTokenRe.MatchString(key):
		return "", fmt.Errorf("это похоже на токен Telegram-бота, а не ключ Hirify — не отправляю: %w", ErrUnauthorized)
	case strings.ContainsAny(key, " \t"):
		return "", fmt.Errorf("в ключе не должно быть пробелов: %w", ErrUnauthorized)
	}
	base := s.hirifyBase()
	if err := checkHirifyBase(base); err != nil {
		return "", err
	}
	a, err := s.opt.API.HirifyMe(ctx, base, key)
	if err != nil {
		return "", err
	}
	return describeHirify(a), nil
}

func describeHirify(a HirifyAccount) string {
	parts := []string{}
	if a.Plan != "" {
		p := "план " + a.Plan
		if a.PlanExpiresAt != "" {
			if t, err := time.Parse(time.RFC3339, a.PlanExpiresAt); err == nil {
				p += " до " + t.Format("2006-01-02")
			}
		}
		parts = append(parts, p)
	}
	if a.Read.Known {
		parts = append(parts, "просмотров вакансий сегодня: "+a.Read.String())
	}
	if a.Reveal.Known {
		parts = append(parts, "раскрытий контактов: "+a.Reveal.String())
	}
	if len(parts) == 0 {
		return "ключ работает"
	}
	return strings.Join(parts, ", ")
}

// ---- readiness report ----

// Report validates the current .env (and, with files, resources and config files).
func (s *Session) Report(ctx context.Context, files bool) []Item {
	var items []Item
	add := func(it Item) { items = append(items, it) }
	val := func(k string) string { return s.current(k) }
	verified := func(name, v string, fn func() (string, error)) Item {
		it := Item{Name: name, Value: Display(name, v)}
		switch {
		case v == "":
			it.Status, it.Note = StatusFail, "не задан"
		case s.opt.NoVerify:
			it.Status, it.Note = StatusSkip, "задан, не проверялся (-no-verify)"
		default:
			note, err := fn()
			if err != nil {
				it.Status, it.Note = StatusFail, err.Error()
			} else {
				it.Status, it.Note = StatusOK, note
			}
		}
		return it
	}

	// Claude
	var models []string
	add(verified("ANTHROPIC_API_KEY", val("ANTHROPIC_API_KEY"), func() (string, error) {
		note, m, err := s.validateAnthropic(ctx, val("ANTHROPIC_API_KEY"))
		models = m
		return note, err
	}))
	for _, k := range []string{"MATCH_MODEL", "CV_MODEL"} {
		if m := s.env.Value(k); m != "" && len(models) > 0 && !slices.Contains(models, m) {
			add(Item{Name: k, Value: m, Status: StatusWarn, Note: "модели нет в списке, доступном ключу — проверь название"})
		}
	}
	if b := s.env.Value("AI_BUDGET_USD"); b != "" {
		if f, err := parseBudget(b); err != nil {
			add(Item{Name: "AI_BUDGET_USD", Value: b, Status: StatusFail, Note: err.Error()})
		} else {
			add(Item{Name: "AI_BUDGET_USD", Value: b, Status: StatusOK, Note: fmt.Sprintf("потолок расходов $%g", f)})
		}
	}

	// Telegram
	token := val("TELEGRAM_BOT_TOKEN")
	tokenOK := false
	add(verified("TELEGRAM_BOT_TOKEN", token, func() (string, error) {
		u, err := s.validateTelegramToken(ctx, token)
		if err != nil {
			return "", err
		}
		tokenOK = true
		return "@" + u.Username + " — https://t.me/" + u.Username, nil
	}))
	chat := val("TELEGRAM_CHAT_ID")
	switch id, err := strconv.ParseInt(chat, 10, 64); {
	case chat == "":
		add(Item{Name: "TELEGRAM_CHAT_ID", Value: Display("TELEGRAM_CHAT_ID", chat), Status: StatusFail, Note: "не задан — запусти мастер, шаг Telegram"})
	case err != nil:
		add(Item{Name: "TELEGRAM_CHAT_ID", Value: chat, Status: StatusFail, Note: "должен быть числом"})
	case s.opt.NoVerify:
		add(Item{Name: "TELEGRAM_CHAT_ID", Value: chat, Status: StatusSkip, Note: "задан, не проверялся (-no-verify)"})
	case !tokenOK:
		add(Item{Name: "TELEGRAM_CHAT_ID", Value: chat, Status: StatusSkip, Note: "не проверялся (нет рабочего токена)"})
	default:
		if c, err := s.opt.API.TelegramChat(ctx, token, id); err != nil {
			add(Item{Name: "TELEGRAM_CHAT_ID", Value: chat, Status: StatusFail, Note: "бот не видит этот чат (нажми Start у бота): " + err.Error()})
		} else {
			add(Item{Name: "TELEGRAM_CHAT_ID", Value: chat, Status: StatusOK, Note: c.Name()})
		}
	}

	// Hirify
	add(verified("HIRIFY_KEY", val("HIRIFY_KEY"), func() (string, error) {
		return s.validateHirify(ctx, val("HIRIFY_KEY"))
	}))

	// Postgres
	pg := val("POSTGRES_PASSWORD")
	switch {
	case pg == "":
		add(Item{Name: "POSTGRES_PASSWORD", Status: StatusFail, Value: "(заглушка)", Note: "не задан — мастер сгенерирует"})
	case !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString(pg):
		add(Item{Name: "POSTGRES_PASSWORD", Value: Mask(pg), Status: StatusWarn, Note: "используй только буквы и цифры (пароль встраивается в URL)"})
	default:
		add(Item{Name: "POSTGRES_PASSWORD", Value: Mask(pg), Status: StatusOK})
	}
	if dsn := val("DATABASE_URL"); dsn == "" {
		add(Item{Name: "DATABASE_URL", Status: StatusFail, Note: "не задан"})
	} else if u, err := url.Parse(dsn); err != nil || u.Scheme == "" {
		add(Item{Name: "DATABASE_URL", Value: MaskURL(dsn), Status: StatusFail, Note: "не URL"})
	} else if p, _ := u.User.Password(); isLocalDSN(u) && pg != "" && p != pg {
		add(Item{Name: "DATABASE_URL", Value: MaskURL(dsn), Status: StatusWarn, Note: "пароль не совпадает с POSTGRES_PASSWORD (важно только для запуска с хоста)"})
	} else {
		add(Item{Name: "DATABASE_URL", Value: MaskURL(dsn), Status: StatusOK, Note: "в docker compose подставляется автоматически"})
	}

	// Web
	if s.env.Value("ADMIN_USER") == "" {
		add(Item{Name: "ADMIN_USER", Status: StatusFail, Note: "не задан"})
	}
	switch ap := val("ADMIN_PASSWORD"); {
	case ap == "":
		add(Item{Name: "ADMIN_PASSWORD", Status: StatusFail, Value: "(пусто)", Note: "не задан — мастер сгенерирует"})
	case len(ap) < 12:
		add(Item{Name: "ADMIN_PASSWORD", Value: Mask(ap), Status: StatusWarn, Note: "короче 12 символов"})
	default:
		add(Item{Name: "ADMIN_PASSWORD", Value: Mask(ap), Status: StatusOK, Note: "логин " + s.env.Value("ADMIN_USER")})
	}
	pub := val("PUBLIC_BASE_URL")
	if pub == "" {
		add(Item{Name: "PUBLIC_BASE_URL", Value: s.env.Value("PUBLIC_BASE_URL"), Status: StatusFail, Note: "не задан или заглушка example.com"})
	} else if u, err := url.Parse(pub); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		add(Item{Name: "PUBLIC_BASE_URL", Value: pub, Status: StatusFail, Note: "нужен http(s)://хост без пути"})
	} else {
		note := "ссылки на резюме будут вести сюда"
		st := StatusOK
		if isLocalHost(u.Hostname()) {
			note = "только локально: ссылки из Telegram откроются лишь на этом компьютере"
		}
		if hasHTTPSProfile(s.env.Value("COMPOSE_PROFILES")) {
			dom := val("CADDY_DOMAIN")
			if dom == "" || dom != u.Hostname() {
				st, note = StatusWarn, fmt.Sprintf("COMPOSE_PROFILES=https, но CADDY_DOMAIN=%q не совпадает с хостом %q", dom, u.Hostname())
			}
		} else if !isLocalHost(u.Hostname()) {
			st, note = StatusWarn, "Caddy выключен (в COMPOSE_PROFILES нет https): нужен свой прокси на 127.0.0.1:8080, иначе ссылки не откроются. Включить Caddy: make setup ARGS=\"-only web\""
		}
		add(Item{Name: "PUBLIC_BASE_URL", Value: pub, Status: st, Note: note})
	}

	// Timezone
	if tz := s.env.Value("USER_TIMEZONE"); tz == "" {
		add(Item{Name: "USER_TIMEZONE", Status: StatusWarn, Note: "не задан — будет UTC"})
	} else if err := checkTimezone(tz); err != nil {
		add(Item{Name: "USER_TIMEZONE", Value: tz, Status: StatusFail, Note: err.Error()})
	} else {
		add(Item{Name: "USER_TIMEZONE", Value: tz, Status: StatusOK})
	}

	if files {
		items = append(items, s.fileItems()...)
	}
	return items
}

func (s *Session) fileItems() []Item {
	var items []Item
	add := func(it Item) { it.File = true; items = append(items, it) }
	res := s.env.Value("RESOURCES_DIR")
	if res == "" {
		res = "resources/private"
	}
	nonEmpty := func(p string) bool {
		st, err := os.Stat(p)
		return err == nil && !st.IsDir() && st.Size() > 0
	}
	cv := filepath.Join(res, "master_cv.md")
	switch {
	case !nonEmpty(s.path(cv)):
		add(Item{Name: cv, Status: StatusFail, Note: "нет: make init-resources и впиши своё полное резюме (docs/SETUP.md, шаг 1)"})
	case s.isSample(cv, "master_cv.md"):
		add(Item{Name: cv, Status: StatusFail, Note: sampleNote})
	default:
		add(Item{Name: cv, Status: StatusOK})
	}
	prof := filepath.Join(res, "profile.md")
	switch {
	case nonEmpty(s.path(prof)) && s.isSample(prof, "profile.md"):
		add(Item{Name: prof, Status: StatusWarn, Note: sampleNote})
	case nonEmpty(s.path(prof)):
		add(Item{Name: prof, Status: StatusOK})
	default:
		// Optional for the services, but without it matching and CVs ignore location, work permit,
		// deal-breakers and CV rules.
		add(Item{Name: prof, Status: StatusWarn, Note: "нет: очень желателен — локация, роли, дилбрейкеры (make init-resources)"})
	}
	sc := s.env.Value("SEARCH_CONFIG")
	if sc == "" || strings.HasPrefix(sc, "/app/") {
		sc = "config/search.json"
	}
	if c, err := SearchStatus(s.path(sc)); err != nil {
		add(Item{Name: sc, Status: StatusFail, Note: err.Error() + " — make setup ARGS=\"-only hirify\" соберёт его из ленты Hirify"})
	} else {
		note := fmt.Sprintf("фильтров: %d", len(c.Filters))
		if c.FeedID != 0 {
			note = fmt.Sprintf("лента %d, %s", c.FeedID, note)
		}
		add(Item{Name: sc, Status: StatusOK, Note: note})
	}
	envName := s.envName()
	setupHint := "make setup"
	if envName != ".env" {
		setupHint = fmt.Sprintf("make setup ARGS=\"-env %s\"", envName)
	}
	if st, err := os.Stat(s.opt.EnvPath); err != nil {
		add(Item{Name: envName, Status: StatusFail, Note: "файла нет — запусти: " + setupHint})
	} else if st.Mode().Perm()&0o077 != 0 {
		add(Item{Name: envName, Status: StatusWarn, Note: fmt.Sprintf("права %o, лучше 600: chmod 600 %s", st.Mode().Perm(), envName)})
	} else {
		add(Item{Name: envName, Status: StatusOK, Note: "права 600"})
	}
	return items
}

// sampleMarker is the fictional candidate of examples/resources.
const sampleMarker = "Alex Example"

const sampleNote = "это образец из examples/ — впишите свои данные (docs/SETUP.md, шаг 1)"

// isSample reports that a personal file is still the fictional sample: byte-identical to
// examples/resources/<name> or still mentioning the sample candidate.
func (s *Session) isSample(rel, name string) bool {
	b, err := os.ReadFile(s.path(rel))
	if err != nil {
		return false
	}
	if bytes.Contains(b, []byte(sampleMarker)) {
		return true
	}
	ex, err := os.ReadFile(s.path(filepath.Join("examples", "resources", name)))
	return err == nil && bytes.Equal(bytes.TrimSpace(b), bytes.TrimSpace(ex))
}

// PrintItems renders a table and returns true when nothing failed.
func PrintItems(w io.Writer, items []Item) bool {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	ok := true
	for _, it := range items {
		if it.Status == StatusFail {
			ok = false
		}
		v := SafeValue(it.Value)
		if r := []rune(v); len(r) > 48 {
			v = string(r[:47]) + "…"
		}
		if v == "" {
			v = " "
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", it.Status.Icon(), it.Name, v, it.Note)
	}
	tw.Flush()
	return ok
}

func parseBudget(v string) (float64, error) {
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil || f <= 0 || f >= 100000 {
		return 0, errors.New("нужна положительная сумма в USD, через точку, например 90")
	}
	return f, nil
}

func isLocalHost(h string) bool {
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func isLocalDSN(u *url.URL) bool { return isLocalHost(u.Hostname()) }

func hasHTTPSProfile(profiles string) bool {
	for _, p := range strings.Split(profiles, ",") {
		if strings.TrimSpace(p) == "https" {
			return true
		}
	}
	return false
}
