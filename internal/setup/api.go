package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Sentinel errors the wizard reacts to.
var (
	// ErrUnauthorized: the service rejected the credential (wrong or revoked key).
	ErrUnauthorized = errors.New("ключ отклонён сервисом")
	// ErrConflict: Telegram getUpdates is blocked by another poller or a webhook.
	ErrConflict = errors.New("telegram: getUpdates занят другим процессом")
)

// AnthropicInfo is the result of a successful key check.
type AnthropicInfo struct {
	Models []string // model ids visible to the key
}

// TGUser is a Telegram user or bot.
type TGUser struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	Username  string `json:"username"`
}

// TGChat is a Telegram chat.
type TGChat struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"`
	Title     string `json:"title"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
}

// Name is a human label for the chat.
func (c TGChat) Name() string {
	name := strings.TrimSpace(c.FirstName + " " + c.LastName)
	if c.Title != "" {
		name = c.Title
	}
	if c.Username != "" {
		if name != "" {
			return name + " (@" + c.Username + ")"
		}
		return "@" + c.Username
	}
	if name == "" {
		return strconv.FormatInt(c.ID, 10)
	}
	return name
}

// TGMessage is the subset of a Telegram message the wizard needs.
type TGMessage struct {
	Chat TGChat `json:"chat"`
	Text string `json:"text"`
	Date int64  `json:"date"`
}

// TGUpdate is one getUpdates item.
type TGUpdate struct {
	UpdateID int64      `json:"update_id"`
	Message  *TGMessage `json:"message"`
}

// HirifyAccount is the useful part of GET /api/agent/me.
type HirifyAccount struct {
	Plan          string
	PlanExpiresAt string
	Read          Allowance
	Reveal        Allowance
}

// Allowance is one daily quota block.
type Allowance struct {
	Limit     *int `json:"limit"`
	Used      int  `json:"used"`
	Remaining int  `json:"remaining"`
	Known     bool `json:"-"`
}

func (a Allowance) String() string {
	if !a.Known {
		return "?"
	}
	if a.Limit != nil {
		return fmt.Sprintf("%d из %d", a.Remaining, *a.Limit)
	}
	return strconv.Itoa(a.Remaining)
}

// Feed is a saved Hirify search.
type Feed struct {
	ID       int64          `json:"id"`
	Name     string         `json:"name"`
	IsActive bool           `json:"is_active"`
	Criteria map[string]any `json:"criteria"`
}

// API is every network call the wizard makes. HTTPAPI is the real one; tests use httptest
// servers through HTTPAPI or a fake.
type API interface {
	AnthropicCheck(ctx context.Context, key string) (AnthropicInfo, error)
	TelegramMe(ctx context.Context, token string) (TGUser, error)
	TelegramUpdates(ctx context.Context, token string, offset int64, wait time.Duration) ([]TGUpdate, error)
	TelegramChat(ctx context.Context, token string, chatID int64) (TGChat, error)
	TelegramSend(ctx context.Context, token string, chatID int64, text string) error
	HirifyMe(ctx context.Context, baseURL, key string) (HirifyAccount, error)
	HirifyFeeds(ctx context.Context, baseURL, key string) ([]Feed, error)
	HirifyPreviewTotal(ctx context.Context, baseURL, key string, filters map[string]string) (int, error)
}

// Default service URLs.
const (
	DefaultAnthropicURL = "https://api.anthropic.com"
	DefaultTelegramURL  = "https://api.telegram.org"
	DefaultHirifyURL    = "https://api.hirify.me"
)

// HTTPAPI talks to the real services. Zero fields mean defaults.
type HTTPAPI struct {
	Client       *http.Client
	AnthropicURL string
	TelegramURL  string
	Timeout      time.Duration // per request, default 20s (long polls add their wait)
}

var _ API = (*HTTPAPI)(nil)

const maxBody = 4 << 20

func (a *HTTPAPI) client() *http.Client {
	if a.Client != nil {
		return a.Client
	}
	return http.DefaultClient
}

func (a *HTTPAPI) timeout() time.Duration {
	if a.Timeout > 0 {
		return a.Timeout
	}
	return 20 * time.Second
}

func base(u, def string) string {
	if u == "" {
		u = def
	}
	return strings.TrimRight(u, "/")
}

// do sends one request and returns status and body. Transport errors are redacted: the
// URL (Telegram puts the token in the path) and the secret never reach the message.
func (a *HTTPAPI) do(ctx context.Context, service, method, url string, hdr map[string]string, body any, extra time.Duration, secret string) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout()+extra)
	defer cancel()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return 0, nil, fmt.Errorf("%s: %s", service, Redact(err.Error(), secret))
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := a.client().Do(req)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, context.DeadlineExceeded) {
			return 0, nil, fmt.Errorf("%s: нет ответа (таймаут)", service)
		}
		var cause error = err
		var ue interface{ Unwrap() error }
		if errors.As(err, &ue) && ue.Unwrap() != nil {
			cause = ue.Unwrap() // drop "Get <url>:" which may contain the token
		}
		return 0, nil, fmt.Errorf("%s: сетевая ошибка: %s", service, Redact(cause.Error(), secret))
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("%s: чтение ответа: %s", service, Redact(err.Error(), secret))
	}
	return resp.StatusCode, b, nil
}

// apiError builds an error from a non-2xx response; 401/403 wrap ErrUnauthorized.
func apiError(service string, status int, msg, secret string) error {
	msg = Redact(strings.TrimSpace(msg), secret)
	if len(msg) > 300 {
		msg = msg[:300] + "…"
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return fmt.Errorf("%s: HTTP %d %s: %w", service, status, msg, ErrUnauthorized)
	}
	return fmt.Errorf("%s: HTTP %d %s", service, status, msg)
}

// ---- Anthropic ----

func (a *HTTPAPI) AnthropicCheck(ctx context.Context, key string) (AnthropicInfo, error) {
	url := base(a.AnthropicURL, DefaultAnthropicURL) + "/v1/models?limit=1000"
	status, b, err := a.do(ctx, "anthropic", http.MethodGet, url,
		map[string]string{"x-api-key": key, "anthropic-version": "2023-06-01"}, nil, 0, key)
	if err != nil {
		return AnthropicInfo{}, err
	}
	return parseAnthropicModels(status, b, key)
}

func parseAnthropicModels(status int, b []byte, key string) (AnthropicInfo, error) {
	if status != http.StatusOK {
		var e struct {
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		return AnthropicInfo{}, apiError("anthropic", status, e.Error.Message, key)
	}
	var r struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return AnthropicInfo{}, fmt.Errorf("anthropic: неожиданный ответ: %w", err)
	}
	info := AnthropicInfo{}
	for _, m := range r.Data {
		info.Models = append(info.Models, m.ID)
	}
	return info, nil
}

// ---- Telegram ----

type tgResp struct {
	OK          bool            `json:"ok"`
	ErrorCode   int             `json:"error_code"`
	Description string          `json:"description"`
	Result      json.RawMessage `json:"result"`
}

func (a *HTTPAPI) telegram(ctx context.Context, token, method string, params any, wait time.Duration, out any) error {
	url := base(a.TelegramURL, DefaultTelegramURL) + "/bot" + token + "/" + method
	status, b, err := a.do(ctx, "telegram", http.MethodPost, url, nil, params, wait, token)
	if err != nil {
		return err
	}
	return parseTelegram(status, b, token, out)
}

func parseTelegram(status int, b []byte, token string, out any) error {
	var r tgResp
	if err := json.Unmarshal(b, &r); err != nil {
		return fmt.Errorf("telegram: неожиданный ответ (HTTP %d)", status)
	}
	if !r.OK {
		code := r.ErrorCode
		if code == 0 {
			code = status
		}
		switch code {
		case http.StatusNotFound: // Telegram answers 404 for a malformed/unknown token
			return fmt.Errorf("telegram: HTTP 404 %s: %w", Redact(r.Description, token), ErrUnauthorized)
		case http.StatusConflict:
			return fmt.Errorf("telegram: %s: %w", Redact(r.Description, token), ErrConflict)
		}
		return apiError("telegram", code, r.Description, token)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(r.Result, out); err != nil {
		return fmt.Errorf("telegram: неожиданный ответ: %w", err)
	}
	return nil
}

func (a *HTTPAPI) TelegramMe(ctx context.Context, token string) (TGUser, error) {
	var u TGUser
	err := a.telegram(ctx, token, "getMe", nil, 0, &u)
	return u, err
}

func (a *HTTPAPI) TelegramUpdates(ctx context.Context, token string, offset int64, wait time.Duration) ([]TGUpdate, error) {
	params := map[string]any{"timeout": int(wait / time.Second), "allowed_updates": []string{"message"}}
	if offset > 0 {
		params["offset"] = offset
	}
	var ups []TGUpdate
	err := a.telegram(ctx, token, "getUpdates", params, wait, &ups)
	return ups, err
}

func (a *HTTPAPI) TelegramChat(ctx context.Context, token string, chatID int64) (TGChat, error) {
	var c TGChat
	err := a.telegram(ctx, token, "getChat", map[string]any{"chat_id": chatID}, 0, &c)
	return c, err
}

func (a *HTTPAPI) TelegramSend(ctx context.Context, token string, chatID int64, text string) error {
	return a.telegram(ctx, token, "sendMessage", map[string]any{"chat_id": chatID, "text": text}, 0, nil)
}

// ---- Hirify ----

type hirifyEnv struct {
	OK    *bool           `json:"ok"`
	Data  json.RawMessage `json:"data"`
	Meta  json.RawMessage `json:"meta"`
	Error json.RawMessage `json:"error"`
	Msg   string          `json:"message"`
}

func (a *HTTPAPI) hirify(ctx context.Context, baseURL, key, method, path string, body any) (hirifyEnv, error) {
	url := base(baseURL, DefaultHirifyURL) + path
	status, b, err := a.do(ctx, "hirify", method, url, map[string]string{"Authorization": "Bearer " + key}, body, 0, key)
	if err != nil {
		return hirifyEnv{}, err
	}
	return parseHirify(status, b, key)
}

func parseHirify(status int, b []byte, key string) (hirifyEnv, error) {
	var env hirifyEnv
	jerr := json.Unmarshal(b, &env)
	if status < 200 || status > 299 || jerr != nil || (env.OK != nil && !*env.OK) {
		msg := env.Msg
		if len(env.Error) > 0 {
			var o struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			var s string
			if json.Unmarshal(env.Error, &o) == nil && (o.Message != "" || o.Code != "") {
				msg = strings.TrimSpace(o.Code + " " + o.Message)
			} else if json.Unmarshal(env.Error, &s) == nil {
				msg = s
			}
		}
		if status >= 200 && status <= 299 && jerr != nil {
			return env, fmt.Errorf("hirify: неожиданный ответ (HTTP %d)", status)
		}
		return env, apiError("hirify", status, msg, key)
	}
	return env, nil
}

func (a *HTTPAPI) HirifyMe(ctx context.Context, baseURL, key string) (HirifyAccount, error) {
	env, err := a.hirify(ctx, baseURL, key, http.MethodGet, "/api/agent/me", nil)
	if err != nil {
		return HirifyAccount{}, err
	}
	return parseHirifyMe(env.Data)
}

func parseHirifyMe(data []byte) (HirifyAccount, error) {
	var d struct {
		Plan          string                     `json:"plan"`
		PlanExpiresAt string                     `json:"plan_expires_at"`
		Quota         map[string]json.RawMessage `json:"quota"`
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return HirifyAccount{}, fmt.Errorf("hirify: неожиданный ответ /me: %w", err)
	}
	pick := func(names ...string) Allowance {
		for _, n := range names {
			if raw, ok := d.Quota[n]; ok {
				var al Allowance
				if json.Unmarshal(raw, &al) == nil {
					al.Known = true
					return al
				}
			}
		}
		return Allowance{}
	}
	return HirifyAccount{
		Plan:          d.Plan,
		PlanExpiresAt: d.PlanExpiresAt,
		Read:          pick("read", "vacancy_opens"),
		Reveal:        pick("reveal", "contact_reveals"),
	}, nil
}

func (a *HTTPAPI) HirifyFeeds(ctx context.Context, baseURL, key string) ([]Feed, error) {
	env, err := a.hirify(ctx, baseURL, key, http.MethodGet, "/api/agent/feeds", nil)
	if err != nil {
		return nil, err
	}
	var feeds []Feed
	if err := json.Unmarshal(env.Data, &feeds); err != nil {
		return nil, fmt.Errorf("hirify: неожиданный ответ /feeds: %w", err)
	}
	return feeds, nil
}

func (a *HTTPAPI) HirifyPreviewTotal(ctx context.Context, baseURL, key string, filters map[string]string) (int, error) {
	body := map[string]any{"filters": filters, "mode": "compact", "per_page": 1}
	env, err := a.hirify(ctx, baseURL, key, http.MethodPost, "/api/agent/filters/preview", body)
	if err != nil {
		return 0, err
	}
	var m struct {
		Total *int `json:"total"`
	}
	if err := json.Unmarshal(env.Meta, &m); err != nil || m.Total == nil {
		return 0, errors.New("hirify: в ответе preview нет meta.total")
	}
	return *m.Total, nil
}
