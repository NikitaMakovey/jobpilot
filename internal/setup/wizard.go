package setup

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Steps of the interactive wizard, in order. Names are accepted by -only.
var Steps = []string{"anthropic", "telegram", "hirify", "web", "timezone"}

// credential describes one secret asked by askCredential.
type credential struct {
	key      string
	secret   bool
	validate func(ctx context.Context, v string) (string, error) // note shown on success
}

// Run is the interactive wizard. only limits it to some steps (nil = all).
func (s *Session) Run(ctx context.Context, only []string) error {
	want := func(step string) bool {
		if len(only) == 0 {
			return true
		}
		for _, o := range only {
			if o == step {
				return true
			}
		}
		return false
	}
	s.printf("jobpilot — настройка ключей. Файл: %s", s.opt.EnvPath)
	if s.created {
		s.printf(" (новый, создаю из .env.example)")
	}
	s.printf("\nКаждый шаг сохраняется сразу; прервать можно в любой момент (Ctrl+C) и запустить снова.\n")
	s.printf("Подсказки: Enter = оставить текущее значение, «-» = пропустить шаг. Секреты при вводе не отображаются.\n")

	steps := []struct {
		name string
		fn   func(context.Context, string) error
	}{
		{"anthropic", s.stepAnthropic},
		{"telegram", s.stepTelegram},
		{"hirify", s.stepHirify},
		{"web", s.stepWeb},
		{"timezone", s.stepTimezone},
	}
	n := 0
	for _, st := range steps {
		if want(st.name) {
			n++
		}
	}
	i := 0
	for _, st := range steps {
		if !want(st.name) {
			continue
		}
		i++
		if err := st.fn(ctx, fmt.Sprintf("%d/%d", i, n)); err != nil && !errors.Is(err, errSkip) {
			return err
		}
	}

	s.printf("\n━━ Итог ━━\n")
	items := s.Report(ctx, true)
	ready := PrintItems(s.out, items)
	s.printf("\n")
	if ready {
		s.printf("Всё готово. Запуск: make up (или docker compose up -d --build). Проверка в любой момент: make check\n")
	} else {
		s.printf("Остались пункты с ❌. Исправь их и проверь: make check (или go run ./cmd/setup -check)\n")
		s.printf("Резюме и профиль кладутся в resources/private/ (папка в .gitignore, в git не попадает): make init-resources.\n")
		s.printf("Пошаговая инструкция: docs/SETUP.md\n")
	}
	return nil
}

func (s *Session) header(step, title string, lines ...string) {
	s.printf("\n━━ Шаг %s. %s ━━\n", step, title)
	for _, l := range lines {
		s.printf("%s\n", l)
	}
}

// askCredential asks for one key until it validates, the user keeps the current value or skips.
// It returns the value that ends up in .env ("" when skipped and nothing was set).
func (s *Session) askCredential(ctx context.Context, c credential) (string, error) {
	cur := s.current(c.key)
	curOK := false
	if cur != "" {
		if s.opt.NoVerify {
			s.printf("Сейчас: %s (не проверяю: -no-verify)\n", Display(c.key, cur))
			curOK = true
		} else if note, err := c.validate(ctx, cur); err == nil {
			s.printf("Сейчас: %s — ✅ %s\n", Display(c.key, cur), note)
			curOK = true
		} else {
			s.printf("Сейчас: %s — ❌ %v\n", Display(c.key, cur), err)
		}
	}
	for {
		prompt := c.key
		if curOK {
			prompt += " (Enter = оставить текущее)"
		}
		prompt += ": "
		var v string
		var err error
		if c.secret {
			v, err = s.askSecret(prompt)
		} else {
			v, err = s.ask(prompt)
		}
		if err != nil {
			return "", err
		}
		switch {
		case v == "" && curOK:
			return cur, nil
		case v == "":
			s.printf("Нужно значение (или «-», чтобы пропустить).\n")
			continue
		case v == "-":
			s.printf("Пропускаю %s.\n", c.key)
			return cur, errSkip
		}
		if s.opt.NoVerify {
			return v, s.set(c.key, v)
		}
		note, verr := c.validate(ctx, v)
		if verr == nil {
			s.printf("✅ %s\n", note)
			return v, s.set(c.key, v)
		}
		s.printf("❌ %v\n", verr)
		if errors.Is(verr, ErrUnauthorized) {
			s.printf("Попробуй ещё раз.\n")
			continue
		}
		save, err := s.yes("Проверить не удалось (сеть?). Сохранить без проверки?", false)
		if err != nil {
			return "", err
		}
		if save {
			return v, s.set(c.key, v)
		}
	}
}

// set assigns and saves immediately, so an interrupted wizard keeps its progress.
func (s *Session) set(key, value string) error {
	s.env.Set(key, value)
	return s.Save()
}

// askValue asks for a visible value with a default and a validator.
func (s *Session) askValue(prompt, def string, check func(string) error) (string, error) {
	for {
		p := prompt
		if def != "" {
			p += " [" + def + "]"
		}
		v, err := s.ask(p + ": ")
		if err != nil {
			return "", err
		}
		if v == "" {
			v = def
		}
		if v == "-" {
			return "", errSkip
		}
		if check != nil {
			if err := check(v); err != nil {
				s.printf("❌ %v\n", err)
				continue
			}
		}
		return v, nil
	}
}

// ---- 1. Anthropic ----

func (s *Session) stepAnthropic(ctx context.Context, n string) error {
	s.header(n, "Claude (Anthropic API)",
		"Claude оценивает вакансии под твой профиль и адаптирует резюме.",
		"Где взять ключ: https://console.anthropic.com/settings/keys → «Create Key» (начинается с sk-ant-).",
		"Баланс пополняется тут: https://console.anthropic.com/settings/billing — без него ключ не работает.")
	_, err := s.askCredential(ctx, credential{key: "ANTHROPIC_API_KEY", secret: true,
		validate: func(ctx context.Context, v string) (string, error) {
			note, _, err := s.validateAnthropic(ctx, v)
			return note, err
		}})
	if err != nil && !errors.Is(err, errSkip) {
		return err
	}
	def := s.env.Value("AI_BUDGET_USD")
	if def == "" {
		def = "90"
	}
	s.printf("Потолок расходов на Claude: при достижении суммы jobpilot перестаёт звать модель.\n")
	v, err := s.askValue("AI_BUDGET_USD, $", def, func(v string) error { _, err := parseBudget(v); return err })
	if err != nil {
		return err
	}
	return s.set("AI_BUDGET_USD", v)
}

// ---- 2. Telegram ----

func (s *Session) stepTelegram(ctx context.Context, n string) error {
	s.header(n, "Telegram-бот",
		"Бот присылает подходящие вакансии с кнопками «Принять / Отклонить» и ссылками на резюме.",
		"1) Открой @BotFather: https://t.me/BotFather → /newbot → имя и username (должен оканчиваться на bot).",
		"2) BotFather пришлёт токен вида 123456789:AAE... — вставь его сюда.",
		"Бот отвечает только тебе: ниже определим твой chat id.")
	var bot TGUser
	token, err := s.askCredential(ctx, credential{key: "TELEGRAM_BOT_TOKEN", secret: true,
		validate: func(ctx context.Context, v string) (string, error) {
			u, err := s.validateTelegramToken(ctx, v)
			if err != nil {
				return "", err
			}
			bot = u
			return "бот @" + u.Username + " — https://t.me/" + u.Username, nil
		}})
	if err != nil {
		return err
	}
	if bot.Username == "" && !s.opt.NoVerify {
		if u, err := s.opt.API.TelegramMe(ctx, token); err == nil {
			bot = u
		}
	}
	return s.stepChatID(ctx, token, bot.Username)
}

func (s *Session) stepChatID(ctx context.Context, token, bot string) error {
	botLink := "твоему боту"
	if bot != "" {
		botLink = "https://t.me/" + bot
	}
	if cur := s.current("TELEGRAM_CHAT_ID"); cur != "" {
		id, perr := strconv.ParseInt(cur, 10, 64)
		known := false
		switch {
		case perr != nil:
			s.printf("Сейчас TELEGRAM_CHAT_ID=%s — ❌ не число\n", cur)
		case s.opt.NoVerify:
			s.printf("Сейчас TELEGRAM_CHAT_ID=%d\n", id)
			known = true
		default:
			if c, err := s.opt.API.TelegramChat(ctx, token, id); err == nil {
				s.printf("Сейчас TELEGRAM_CHAT_ID=%d — ✅ %s\n", id, c.Name())
				known = true
			} else {
				s.printf("Сейчас TELEGRAM_CHAT_ID=%d — ❌ %v\n", id, err)
			}
		}
		if known {
			v, err := s.ask("Enter = оставить, «a» = определить заново, или введи chat id: ")
			if err != nil {
				return err
			}
			switch v {
			case "":
				return nil
			case "-":
				return errSkip
			case "a", "а":
			default:
				return s.manualChatID(ctx, token, v)
			}
		}
	}
	for {
		if s.opt.NoVerify {
			return s.manualChatID(ctx, token, "")
		}
		s.printf("Открой %s и нажми «Start» (или отправь /start). Жду до %s… (Ctrl+C — ввести вручную)\n",
			botLink, s.opt.TelegramWait.Round(1e9))
		chat, err := s.detectChat(ctx, token)
		switch {
		case errors.Is(err, ErrConflict):
			s.printf("❌ Telegram ответил 409: этого бота уже кто-то читает (запущенный jobpilot sender или webhook).\n")
			s.printf("   Останови его: docker compose stop sender — и выбери «a» ещё раз. Или введи chat id вручную.\n")
			return s.manualChatID(ctx, token, "")
		case err != nil:
			s.printf("Не дождался /start: %v\n", err)
			return s.manualChatID(ctx, token, "")
		}
		ok, err := s.yes(fmt.Sprintf("Нашёл чат: %s, chat id %d. Это ты?", chatLabel(chat), chat.ID), true)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		return s.saveChat(ctx, token, chat.ID)
	}
}

func (s *Session) manualChatID(ctx context.Context, token, v string) error {
	for {
		if v == "" {
			var err error
			v, err = s.ask("Введи chat id числом (узнать: https://t.me/userinfobot), «-» = пропустить: ")
			if err != nil {
				return err
			}
		}
		if v == "-" || v == "" {
			return errSkip
		}
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id == 0 {
			s.printf("❌ chat id — это число, например 123456789.\n")
			v = ""
			continue
		}
		return s.saveChat(ctx, token, id)
	}
}

// saveChat stores the chat id and sends a test message there.
func (s *Session) saveChat(ctx context.Context, token string, id int64) error {
	if err := s.set("TELEGRAM_CHAT_ID", strconv.FormatInt(id, 10)); err != nil {
		return err
	}
	if s.opt.NoVerify {
		return nil
	}
	if err := s.opt.API.TelegramSend(ctx, token, id, "✅ jobpilot подключён"); err != nil {
		s.printf("⚠️  chat id сохранён, но тестовое сообщение не ушло: %v\n", err)
		s.printf("   Убедись, что нажал «Start» у бота, и проверь: make check\n")
		return nil
	}
	s.printf("✅ TELEGRAM_CHAT_ID=%d сохранён, тестовое сообщение отправлено — проверь Telegram.\n", id)
	return nil
}

// errNoStart: nobody sent /start in time.
var errNoStart = errors.New("сообщение /start не пришло")

// detectChat waits for a /start sent to the bot. A /start sent up to 10 minutes before the
// wizard started also counts (the user may have pressed Start while reading the hint).
func (s *Session) detectChat(ctx context.Context, token string) (TGChat, error) {
	start := s.opt.Now()
	deadline := start.Add(s.opt.TelegramWait)
	ups, err := s.opt.API.TelegramUpdates(ctx, token, 0, 0)
	if err != nil {
		return TGChat{}, err
	}
	if c, ok := findStart(ups, start.Unix()-startWindow); ok {
		return c, nil
	}
	offset := nextOffset(ups, 0)
	pctx, stop := s.opt.Interruptible(ctx)
	defer stop()
	for {
		left := deadline.Sub(s.opt.Now())
		if left <= 0 {
			return TGChat{}, errNoStart
		}
		wait := min(left, 25e9)
		wait = max(wait, 1e9)
		ups, err := s.opt.API.TelegramUpdates(pctx, token, offset, wait)
		if pctx.Err() != nil {
			if ctx.Err() != nil {
				return TGChat{}, ctx.Err()
			}
			return TGChat{}, errors.New("прервано")
		}
		if err != nil {
			return TGChat{}, err
		}
		if c, ok := findStart(ups, 0); ok {
			return c, nil
		}
		offset = nextOffset(ups, offset)
	}
}

// startWindow is how old (seconds) a /start may be to count: the user may have pressed Start
// while reading the hint, but a day-old /start from someone else must not.
const startWindow = 600

// isStart reports a private-chat /start message dated at or after notBefore. Groups never
// count: vacancies, HR contacts and CV links must go to the owner only.
func isStart(m *TGMessage, notBefore int64) bool {
	if m == nil || m.Date < notBefore || m.Chat.Type != "private" {
		return false
	}
	t := strings.TrimSpace(m.Text)
	return t == "/start" || strings.HasPrefix(t, "/start ") || strings.HasPrefix(t, "/start@")
}

// findStart returns the chat of the latest private /start message dated at or after notBefore.
func findStart(ups []TGUpdate, notBefore int64) (TGChat, bool) {
	for i := len(ups) - 1; i >= 0; i-- {
		if m := ups[i].Message; isStart(m, notBefore) {
			return m.Chat, true
		}
	}
	return TGChat{}, false
}

// startChats returns the distinct private chats that sent /start at or after notBefore.
func startChats(ups []TGUpdate, notBefore int64) []TGChat {
	var out []TGChat
	seen := map[int64]bool{}
	for _, u := range ups {
		if m := u.Message; isStart(m, notBefore) && !seen[m.Chat.ID] {
			seen[m.Chat.ID] = true
			out = append(out, m.Chat)
		}
	}
	return out
}

// chatLabel is the chat name plus @username, so the user can tell a stranger from themself.
func chatLabel(c TGChat) string {
	l := c.Name()
	if c.Username != "" && !strings.Contains(l, "@"+c.Username) {
		l += " (@" + c.Username + ")"
	}
	return l
}

func nextOffset(ups []TGUpdate, cur int64) int64 {
	for _, u := range ups {
		if u.UpdateID+1 > cur {
			cur = u.UpdateID + 1
		}
	}
	return cur
}

// ---- 3. Hirify ----

func (s *Session) stepHirify(ctx context.Context, n string) error {
	s.header(n, "Hirify",
		"Hirify — источник вакансий. Нужен аккаунт на https://hirify.me и агентский API-ключ.",
		"В отдельном терминале (нужен Node.js 18+):",
		"  npx -y hirify-cli login",
		`  npx -y hirify-cli api call keys.create --data '{"label":"jobpilot"}' --json`,
		"Ключ показывается ОДИН раз — скопируй его из ответа и вставь сюда.")
	key, err := s.askCredential(ctx, credential{key: "HIRIFY_KEY", secret: true,
		validate: s.validateHirify})
	if err != nil {
		return err
	}
	if s.opt.NoVerify {
		s.printf("-no-verify: выбор ленты пропущен (нужна сеть) — создайте %s вручную (docs/SETUP.md, шаг 3)\n", s.searchPath())
		s.printf("или позже запустите: make setup ARGS=\"-only hirify\"\n")
		return nil
	}
	return s.stepSearch(ctx, key)
}

func (s *Session) searchPath() string {
	sc := s.env.Value("SEARCH_CONFIG")
	if sc == "" || strings.HasPrefix(sc, "/app/") {
		sc = "config/search.json"
	}
	return sc
}

// stepSearch builds config/search.json from one of the user's saved Hirify feeds.
func (s *Session) stepSearch(ctx context.Context, key string) error {
	rel := s.searchPath()
	path := s.path(rel)
	existing, _ := os.ReadFile(path)
	def := true
	if c, err := SearchStatus(path); err == nil {
		s.printf("\n%s уже есть: лента %d, %s\n", rel, c.FeedID, FiltersSummary(c.Filters, 100))
		def = false
	}
	ok, err := s.yes(fmt.Sprintf("Собрать %s из твоей сохранённой ленты (фильтра) Hirify?", rel), def)
	if err != nil || !ok {
		return err
	}
	feeds, err := s.opt.API.HirifyFeeds(ctx, s.hirifyBase(), key)
	if err != nil {
		s.printf("❌ Не получил ленты: %v\n", err)
		return nil
	}
	if len(feeds) == 0 {
		s.printf("У тебя нет сохранённых лент. Создай фильтр на https://hirify.me (поиск → «Сохранить»),\n")
		s.printf("затем перезапусти: make setup ARGS=\"-only hirify\". Текущий %s не трогаю.\n", rel)
		return nil
	}
	s.printf("Твои ленты:\n")
	for i, f := range feeds {
		state := ""
		if !f.IsActive {
			state = " (выключена)"
		}
		s.printf("  %d) #%d %s%s\n     %s\n", i+1, f.ID, f.Name, state, FiltersSummary(CriteriaToFilters(f.Criteria), 110))
	}
	for {
		v, err := s.ask(fmt.Sprintf("Номер ленты 1-%d (Enter = не менять %s): ", len(feeds), rel))
		if err != nil {
			return err
		}
		if v == "" || v == "-" {
			return nil
		}
		i, err := strconv.Atoi(v)
		if err != nil || i < 1 || i > len(feeds) {
			s.printf("Введи номер из списка.\n")
			continue
		}
		feed := feeds[i-1]
		filters := CriteriaToFilters(feed.Criteria)
		if dropped := ReservedCriteria(feed.Criteria); len(dropped) > 0 {
			s.printf("ℹ️  %s из ленты не переношу: порядок и период выборки задаёт jobpilot.\n", strings.Join(dropped, ", "))
		}
		if len(filters) == 0 {
			s.printf("❌ У этой ленты нет критериев — будут все вакансии подряд. Выбери другую.\n")
			continue
		}
		s.printf("Фильтры: %s\n", FiltersSummary(filters, 0))
		for _, period := range []string{"month", "week"} {
			f := map[string]string{}
			for k, v := range filters {
				f[k] = v
			}
			f["period"] = period
			if total, err := s.opt.API.HirifyPreviewTotal(ctx, s.hirifyBase(), key, f); err != nil {
				s.printf("  %s: не удалось посчитать (%v)\n", periodRU(period), err)
			} else {
				s.printf("  вакансий за %s: %d\n", periodRU(period), total)
			}
		}
		ok, err := s.yes(fmt.Sprintf("Записать в %s?", rel), true)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		b, err := BuildSearchConfig(feed, existing, s.opt.Now())
		if err != nil {
			return fmt.Errorf("search.json: %w", err)
		}
		if err := writeAtomic(path, b, 0o644); err != nil {
			return fmt.Errorf("запись %s: %w", rel, err)
		}
		s.printf("✅ %s записан (лента #%d). Если сервисы уже запущены: docker compose restart syncer (на сервере — make deploy)\n", rel, feed.ID)
		return nil
	}
}

func periodRU(p string) string {
	switch p {
	case "month":
		return "месяц"
	case "week":
		return "неделю"
	}
	return p
}

// ---- 4. Web, passwords, database ----

var domainRe = regexp.MustCompile(`^(?i)[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// parseDomain accepts "jobs.example.org", "https://jobs.example.org/" and returns the host.
func parseDomain(v string) (string, error) {
	v = strings.TrimSpace(v)
	if strings.Contains(v, "://") {
		u, err := url.Parse(v)
		if err != nil || u.Host == "" {
			return "", errors.New("не разобрал адрес")
		}
		v = u.Hostname()
	}
	v = strings.TrimSuffix(strings.ToLower(v), "/")
	if !domainRe.MatchString(v) {
		return "", errors.New("нужен домен вида jobs.mydomain.com")
	}
	return v, nil
}

func (s *Session) localURL() string {
	port := s.env.Value("WEB_PORT")
	if port == "" {
		port = "8080"
	}
	return "http://localhost:" + port
}

func (s *Session) stepWeb(ctx context.Context, n string) error {
	s.header(n, "Веб-доступ и пароли",
		"jobpilot отдаёт PDF-резюме по ссылкам из Telegram и страницу очереди /queue.",
		"Есть сервер с доменом? Введи домен (например jobs.mydomain.com): Caddy сам получит HTTPS-сертификат.",
		"Для этого A-запись домена должна указывать на сервер, а порты 80 и 443 — быть открыты.",
		"Нет сервера — оставь пустым: всё будет работать локально на "+s.localURL()+".")
	cur := s.current("PUBLIC_BASE_URL")
	prompt := "Домен (Enter = только локально): "
	if cur != "" {
		s.printf("Сейчас PUBLIC_BASE_URL=%s\n", cur)
		prompt = "Домен (Enter = оставить, «local» = только локально): "
	}
	for {
		v, err := s.ask(prompt)
		if err != nil {
			return err
		}
		if v == "-" || (v == "" && cur != "") {
			break
		}
		if v == "" || strings.EqualFold(v, "local") || strings.EqualFold(v, "localhost") {
			s.env.Set("PUBLIC_BASE_URL", s.localURL())
			s.env.Set("CADDY_DOMAIN", "localhost")
			if hasHTTPSProfile(s.env.Value("COMPOSE_PROFILES")) {
				s.env.Set("COMPOSE_PROFILES", "")
			}
			if err := s.Save(); err != nil {
				return err
			}
			s.printf("✅ PUBLIC_BASE_URL=%s (ссылки из Telegram откроются только на этом компьютере)\n", s.localURL())
			break
		}
		host, err := parseDomain(v)
		if err != nil {
			s.printf("❌ %v\n", err)
			continue
		}
		s.env.Set("PUBLIC_BASE_URL", "https://"+host)
		s.env.Set("CADDY_DOMAIN", host)
		https, err := s.yes("Включить HTTPS-прокси Caddy по умолчанию (COMPOSE_PROFILES=https)?", true)
		if err != nil {
			return err
		}
		if https {
			s.env.Set("COMPOSE_PROFILES", "https")
		}
		if err := s.Save(); err != nil {
			return err
		}
		s.printf("✅ PUBLIC_BASE_URL=https://%s\n", host)
		break
	}

	user := s.env.Value("ADMIN_USER")
	if user == "" {
		user = "admin"
	}
	user, err := s.askValue("Логин для страницы /queue (ADMIN_USER)", user, func(v string) error {
		if strings.ContainsAny(v, ": \t") {
			return errors.New("без пробелов и двоеточий")
		}
		return nil
	})
	if err != nil && !errors.Is(err, errSkip) {
		return err
	}
	if user != "" {
		s.env.Set("ADMIN_USER", user)
	}
	if err := s.ensureGenerated(); err != nil {
		return err
	}
	return s.Save()
}

// ensureGenerated fills ADMIN_PASSWORD, POSTGRES_* and DATABASE_URL when they are missing.
// Existing passwords are never replaced: the database volume is initialised with the first one.
func (s *Session) ensureGenerated() error {
	if s.env.Value("ADMIN_USER") == "" {
		s.env.Set("ADMIN_USER", "admin")
	}
	if ap := s.current("ADMIN_PASSWORD"); ap == "" {
		pw, err := GeneratePassword(16)
		if err != nil {
			return err
		}
		s.env.Set("ADMIN_PASSWORD", pw)
		s.printf("🔑 ADMIN_PASSWORD сгенерирован (%s). Посмотреть — только в своём терминале, не в чате с ассистентом: grep ADMIN_PASSWORD %s\n", Mask(pw), s.envName())
	} else {
		s.printf("ADMIN_PASSWORD уже задан (%s) — оставляю.\n", Mask(ap))
	}
	if s.env.Value("POSTGRES_USER") == "" {
		s.env.Set("POSTGRES_USER", "jobpilot")
	}
	if s.env.Value("POSTGRES_DB") == "" {
		s.env.Set("POSTGRES_DB", "jobpilot")
	}
	pg := s.current("POSTGRES_PASSWORD")
	if pg == "" {
		pw, err := GeneratePassword(24)
		if err != nil {
			return err
		}
		pg = pw
		s.env.Set("POSTGRES_PASSWORD", pg)
		s.printf("🔑 POSTGRES_PASSWORD сгенерирован (%s).\n", Mask(pg))
		s.printf("   Если postgres уже запускался со старым паролем, БД его не примет: верни старое значение\n")
		s.printf("   или пересоздай пустую БД: docker compose down -v (удалит все данные).\n")
	}
	dsn := s.env.Value("DATABASE_URL")
	if u, err := url.Parse(dsn); dsn == "" || IsPlaceholder("DATABASE_URL", dsn) || (err == nil && isLocalDSN(u)) {
		want := (&url.URL{
			Scheme:   "postgres",
			User:     url.UserPassword(s.env.Value("POSTGRES_USER"), pg),
			Host:     "127.0.0.1:5432",
			Path:     "/" + s.env.Value("POSTGRES_DB"),
			RawQuery: "sslmode=disable",
		}).String()
		if want != dsn {
			s.env.Set("DATABASE_URL", want)
		}
	}
	return nil
}

func (s *Session) envName() string {
	if rel, err := relPath(s.opt.Dir, s.opt.EnvPath); err == nil {
		return rel
	}
	return s.opt.EnvPath
}

// ---- 5. Timezone ----

func (s *Session) stepTimezone(ctx context.Context, n string) error {
	s.header(n, "Часовой пояс",
		"Нужен для времени в сообщениях бота. Формат IANA: Europe/Berlin, Asia/Almaty, America/New_York.")
	def := s.env.Value("USER_TIMEZONE")
	if def == "" {
		def = s.opt.Timezone()
	}
	tz, err := s.askValue("USER_TIMEZONE", def, checkTimezone)
	if err != nil {
		return err
	}
	if err := s.set("USER_TIMEZONE", tz); err != nil {
		return err
	}
	s.printf("✅ USER_TIMEZONE=%s\n", tz)
	return nil
}
