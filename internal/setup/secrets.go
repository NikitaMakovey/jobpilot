package setup

import (
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"regexp"
	"strings"
)

// Mask hides everything but the last 4 characters. Short values are hidden completely.
func Mask(s string) string {
	r := []rune(s)
	switch {
	case len(r) == 0:
		return ""
	case len(r) <= 8:
		return "****"
	}
	return "****" + string(r[len(r)-4:])
}

// Redact replaces every occurrence of each non-empty secret in s with its mask.
func Redact(s string, secrets ...string) string {
	for _, sec := range secrets {
		if len(sec) >= 4 {
			s = strings.ReplaceAll(s, sec, Mask(sec))
		}
	}
	return s
}

// MaskURL hides the password of a URL (postgres://user:****1234@host/db).
func MaskURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.User == nil {
		return s
	}
	pw, ok := u.User.Password()
	if !ok {
		return s
	}
	return strings.Replace(s, ":"+pw+"@", ":"+Mask(pw)+"@", 1)
}

// GeneratePassword returns n random bytes as hex (URL- and shell-safe).
func GeneratePassword(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// secretKeys are never shown in full.
var secretKeys = map[string]bool{
	"ANTHROPIC_API_KEY":  true,
	"TELEGRAM_BOT_TOKEN": true,
	"HIRIFY_KEY":         true,
	"POSTGRES_PASSWORD":  true,
	"ADMIN_PASSWORD":     true,
}

// Display renders a value for output: secrets masked, URLs with their password masked.
func Display(key, value string) string {
	if value == "" {
		return "(пусто)"
	}
	if secretKeys[key] || LooksSecret(value) {
		return Mask(value)
	}
	if strings.Contains(value, "://") {
		return MaskURL(value)
	}
	return value
}

// secretShapeRe matches values shaped like credentials: Telegram bot tokens, sk-... API keys,
// and long unbroken token-like strings (letters, digits, '_' or '-').
var secretShapeRe = regexp.MustCompile(`(^[0-9]{5,}:[A-Za-z0-9_-]{20,}$)|(^sk-[A-Za-z0-9_-]{8,})|(^[A-Za-z0-9_-]{32,}$)`)

// LooksSecret reports values that look like a credential even under a non-secret key (for
// example a bot token pasted into TELEGRAM_CHAT_ID), so they are masked in every output.
func LooksSecret(value string) bool {
	return secretShapeRe.MatchString(strings.TrimSpace(value))
}

// SafeValue masks value if it looks like a credential, otherwise returns it unchanged.
func SafeValue(value string) string {
	if LooksSecret(value) {
		return Mask(value)
	}
	return value
}

// IsPlaceholder reports values that come from .env.example and mean "not set yet".
func IsPlaceholder(key, value string) bool {
	v := strings.TrimSpace(value)
	switch {
	case v == "":
		return true
	case strings.Contains(v, "change-me"):
		return true
	case key == "TELEGRAM_CHAT_ID" && v == "0":
		return true
	case (key == "PUBLIC_BASE_URL" || key == "CADDY_DOMAIN") && strings.Contains(v, "example.com"):
		return true
	}
	return false
}
