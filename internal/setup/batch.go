package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func checkTimezone(v string) error {
	if strings.EqualFold(strings.TrimSpace(v), "Local") {
		return errors.New("нужно имя зоны IANA, например Europe/Berlin")
	}
	if _, err := time.LoadLocation(v); err != nil {
		return errors.New("неизвестная зона IANA, пример: Europe/Berlin")
	}
	return nil
}

func relPath(dir, p string) (string, error) {
	ad, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	ap, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.Rel(ad, ap)
}

// knownKeys are keys the wizard understands even if .env.example lacks them.
var knownKeys = map[string]bool{
	"ANTHROPIC_API_KEY": true, "AI_BUDGET_USD": true, "TELEGRAM_BOT_TOKEN": true, "TELEGRAM_CHAT_ID": true,
	"HIRIFY_KEY": true, "HIRIFY_BASE_URL": true, "PUBLIC_BASE_URL": true, "CADDY_DOMAIN": true,
	"ADMIN_USER": true, "ADMIN_PASSWORD": true, "POSTGRES_USER": true, "POSTGRES_PASSWORD": true,
	"POSTGRES_DB": true, "DATABASE_URL": true, "USER_TIMEZONE": true, "COMPOSE_PROFILES": true,
}

// Batch merges KEY=VALUE lines from r into .env, fills generated values and defaults,
// validates everything and prints a table. It returns false when a credential failed.
func (s *Session) Batch(ctx context.Context, r io.Reader, source string) (bool, error) {
	kvs, lineErrs, err := ParseKV(r)
	if err != nil {
		return false, fmt.Errorf("чтение %s: %w", source, err)
	}
	for _, le := range lineErrs {
		s.printf("⚠️  %s: %v (строка пропущена)\n", source, le)
	}
	if len(kvs) == 0 {
		return false, fmt.Errorf("в %s нет ни одной строки KEY=VALUE", source)
	}
	known := map[string]bool{}
	for _, l := range s.env.example {
		if l.key != "" {
			known[l.key] = true
		}
	}
	for _, k := range s.env.Keys() {
		known[k] = true
	}
	accepted := 0
	given := map[string]bool{}
	for _, kv := range kvs {
		if kv.Value == "" {
			// "KEY=" (e.g. copied from .env.example) must not erase a working secret.
			if s.current(kv.Key) != "" {
				s.printf("ℹ️  %s: пустое значение — оставляю текущее (%s)\n", kv.Key, Display(kv.Key, s.current(kv.Key)))
			} else {
				s.printf("ℹ️  %s: пустое значение — пропускаю\n", kv.Key)
			}
			continue
		}
		if !known[kv.Key] && !knownKeys[kv.Key] {
			// The name could be a secret pasted without KEY= — show it masked.
			s.printf("⚠️  %s: неизвестный ключ, записываю как есть\n", Mask(kv.Key))
		}
		s.env.Set(kv.Key, kv.Value)
		given[kv.Key] = true
		accepted++
	}
	s.printf("Принято ключей: %d из %s\n", accepted, source)

	// PUBLIC_BASE_URL: accept a bare domain and keep CADDY_DOMAIN in step with it.
	if pub := s.current("PUBLIC_BASE_URL"); given["PUBLIC_BASE_URL"] && pub != "" {
		if !strings.Contains(pub, "://") {
			if host, err := parseDomain(pub); err == nil {
				pub = "https://" + host
				s.env.Set("PUBLIC_BASE_URL", pub)
				s.printf("PUBLIC_BASE_URL без схемы — записываю %s\n", SafeValue(pub))
			}
		}
		if u, err := url.Parse(pub); err == nil && u.Hostname() != "" && !isLocalHost(u.Hostname()) {
			if dom := s.current("CADDY_DOMAIN"); !given["CADDY_DOMAIN"] && dom != u.Hostname() {
				s.env.Set("CADDY_DOMAIN", u.Hostname())
				s.printf("CADDY_DOMAIN=%s (по PUBLIC_BASE_URL)\n", u.Hostname())
			}
			if !hasHTTPSProfile(s.env.Value("COMPOSE_PROFILES")) {
				s.printf("ℹ️  HTTPS-прокси Caddy выключен. Включить: добавьте COMPOSE_PROFILES=https или запустите make setup ARGS=\"-only web\".\n")
			}
		}
	}

	// Defaults for what the file did not carry.
	if s.current("PUBLIC_BASE_URL") == "" {
		s.env.Set("PUBLIC_BASE_URL", s.localURL())
		if s.current("CADDY_DOMAIN") == "" {
			s.env.Set("CADDY_DOMAIN", "localhost")
		}
		s.printf("PUBLIC_BASE_URL не задан — ставлю %s (только локально).\n", s.localURL())
	}
	if tz := s.env.Value("USER_TIMEZONE"); tz != "" {
		if err := checkTimezone(tz); err != nil {
			s.printf("⚠️  USER_TIMEZONE=%s: %v — ставлю пояс компьютера.\n", SafeValue(tz), err)
			s.env.Set("USER_TIMEZONE", "")
		}
	}
	if s.env.Value("USER_TIMEZONE") == "" {
		tz := s.opt.Timezone()
		if checkTimezone(tz) != nil {
			tz = "UTC"
		}
		s.env.Set("USER_TIMEZONE", tz)
		s.printf("USER_TIMEZONE не задан — ставлю %s.\n", tz)
	}
	if s.env.Value("AI_BUDGET_USD") == "" {
		s.env.Set("AI_BUDGET_USD", "90")
	}
	if err := s.ensureGenerated(); err != nil {
		return false, err
	}

	// Chat id: one getUpdates look-up if the token is there. Only a private /start from the
	// last 10 minutes counts, and only when exactly one chat sent it: nobody confirms here.
	if token := s.current("TELEGRAM_BOT_TOKEN"); token != "" && s.current("TELEGRAM_CHAT_ID") == "" && !s.opt.NoVerify {
		ups, err := s.opt.API.TelegramUpdates(ctx, token, 0, 0)
		chats := startChats(ups, s.opt.Now().Unix()-startWindow)
		switch {
		case errors.Is(err, ErrConflict):
			s.printf("⚠️  TELEGRAM_CHAT_ID: getUpdates занят (запущен sender?) — docker compose stop sender и повтори.\n")
		case err != nil:
			s.printf("⚠️  TELEGRAM_CHAT_ID: не смог прочитать сообщения бота: %v\n", err)
		case len(chats) == 1:
			c := chats[0]
			s.env.Set("TELEGRAM_CHAT_ID", strconv.FormatInt(c.ID, 10))
			s.printf("TELEGRAM_CHAT_ID определён по /start: %d — %s. Если это не вы: make setup ARGS=\"-only telegram\"\n", c.ID, chatLabel(c))
			if err := s.opt.API.TelegramSend(ctx, token, c.ID, "✅ jobpilot подключён"); err != nil {
				s.printf("⚠️  тестовое сообщение не ушло: %v\n", err)
			}
		case len(chats) > 1:
			names := make([]string, 0, len(chats))
			for _, c := range chats {
				names = append(names, chatLabel(c))
			}
			s.printf("⚠️  TELEGRAM_CHAT_ID: /start прислали несколько чатов (%s) — не выбираю сам.\n", strings.Join(names, "; "))
			s.printf("   Выберите свой: make setup ARGS=\"-only telegram\"\n")
		default:
			s.printf("TELEGRAM_CHAT_ID: за последние 10 минут никто не написал боту /start в личку.\n")
			s.printf("   Нажмите «Start» у своего бота и запустите: make setup ARGS=\"-only telegram\"\n")
		}
	}

	if err := s.Save(); err != nil {
		return false, err
	}
	s.printf("Сохранено в %s (права 600).\n\n", s.envName())

	items := s.Report(ctx, true)
	ok := true
	for _, it := range items {
		if it.Status == StatusFail && !it.File {
			ok = false
		}
	}
	PrintItems(s.out, items)
	return ok, nil
}

// Check prints the readiness checklist without changing anything; true means ready.
func (s *Session) Check(ctx context.Context) bool {
	if s.created {
		s.printf("❌ %s не найден — запусти мастер: make setup\n\n", s.envName())
	}
	ready := PrintItems(s.out, s.Report(ctx, true))
	s.printf("\n")
	if ready && !s.created {
		s.printf("✅ Готово к запуску: make up\n")
		return true
	}
	s.printf("❌ Не готово: исправь пункты с ❌ (мастер: make setup, отдельный шаг: make setup ARGS=\"-only telegram\").\n")
	return false
}
