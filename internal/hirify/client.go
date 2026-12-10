// Package hirify is a client for the Hirify agent REST API (https://api.hirify.me/api/agent/*).
//
// Metering: Search and Account are free (rate-limited); Read spends 1 vacancy open from the
// daily allowance (same-day repeats are free); Reveal spends 1 scarce contact reveal and is
// never retried automatically.
package hirify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

const (
	defaultMaxAttempts = 5
	maxRetryWait       = 2 * time.Minute
	maxBodyBytes       = 8 << 20
)

// Client talks to the Hirify agent API. Safe for concurrent use.
type Client struct {
	baseURL     string
	key         string
	http        *http.Client
	searchLim   *rate.Limiter
	readLim     *rate.Limiter
	maxAttempts int
	baseBackoff time.Duration
	logger      *slog.Logger
	sleep       func(ctx context.Context, d time.Duration) error
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient sets the underlying HTTP client (default: 30s timeout).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// WithLogger sets the logger (default slog.Default()).
func WithLogger(l *slog.Logger) Option { return func(c *Client) { c.logger = l } }

// WithRateLimits overrides the per-second limits for search and read/reveal/account calls.
func WithRateLimits(searchPerSec, readPerSec float64) Option {
	return func(c *Client) {
		c.searchLim = rate.NewLimiter(rate.Limit(searchPerSec), 1)
		c.readLim = rate.NewLimiter(rate.Limit(readPerSec), max(1, int(readPerSec)))
	}
}

// WithRetry sets max attempts for GETs (>=1) and the base exponential backoff.
func WithRetry(maxAttempts int, baseBackoff time.Duration) Option {
	return func(c *Client) {
		c.maxAttempts = max(1, maxAttempts)
		c.baseBackoff = baseBackoff
	}
}

// New creates a client. baseURL e.g. "https://api.hirify.me"; key is the agent API key.
// Defaults: search 1 req/s, reads 5 req/s (Hirify: search 60/min, read 600/min).
func New(baseURL, key string, opts ...Option) *Client {
	c := &Client{
		baseURL:     strings.TrimRight(baseURL, "/"),
		key:         key,
		http:        &http.Client{Timeout: 30 * time.Second},
		searchLim:   rate.NewLimiter(rate.Limit(1), 1),
		readLim:     rate.NewLimiter(rate.Limit(5), 5),
		maxAttempts: defaultMaxAttempts,
		baseBackoff: time.Second,
		logger:      slog.Default(),
		sleep:       sleepCtx,
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// envelope is {"ok":true,"data":...,"meta":...}.
type envelope struct {
	OK   *bool           `json:"ok"`
	Data json.RawMessage `json:"data"`
	Meta json.RawMessage `json:"meta"`
}

// EncodeFilters renders filters as a query string with sorted keys. Comma lists stay literal
// ("skills=go,docker"), every other reserved character is escaped.
func EncodeFilters(filters map[string]string) string {
	keys := make([]string, 0, len(filters))
	for k := range filters {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		if b.Len() > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(k))
		b.WriteByte('=')
		b.WriteString(strings.ReplaceAll(url.QueryEscape(filters[k]), "%2C", ","))
	}
	return b.String()
}

// Search lists compact vacancy cards: GET /api/agent/vacancies?<filters>&page=N&per_page=N.
func (c *Client) Search(ctx context.Context, filters map[string]string, page, perPage int) (Page, error) {
	q := EncodeFilters(filters)
	extra := url.Values{}
	if page > 0 {
		extra.Set("page", strconv.Itoa(page))
	}
	if perPage > 0 {
		extra.Set("per_page", strconv.Itoa(perPage))
	}
	if e := extra.Encode(); e != "" {
		if q != "" {
			q += "&"
		}
		q += e
	}
	path := "/api/agent/vacancies"
	if q != "" {
		path += "?" + q
	}
	env, err := c.get(ctx, c.searchLim, path)
	if err != nil {
		return Page{}, err
	}
	return parseSearch(env)
}

func parseSearch(env envelope) (Page, error) {
	var raws []json.RawMessage
	if err := json.Unmarshal(env.Data, &raws); err != nil {
		return Page{}, fmt.Errorf("hirify: decode search data: %w", err)
	}
	p := Page{Cards: make([]Card, 0, len(raws))}
	for _, r := range raws {
		var card Card
		if err := json.Unmarshal(r, &card); err != nil {
			return Page{}, fmt.Errorf("hirify: decode card: %w", err)
		}
		card.Raw = append(json.RawMessage(nil), r...)
		p.Cards = append(p.Cards, card)
	}
	if len(env.Meta) > 0 {
		var m struct {
			Page     int    `json:"page"`
			PerPage  int    `json:"per_page"`
			Total    int    `json:"total"`
			LastPage int    `json:"last_page"`
			Mode     string `json:"mode"`
		}
		if err := json.Unmarshal(env.Meta, &m); err == nil {
			p.Page, p.PerPage, p.Total, p.LastPage, p.Mode = m.Page, m.PerPage, m.Total, m.LastPage, m.Mode
		}
	}
	return p, nil
}

// Read fetches one full vacancy: GET /api/agent/vacancies/{id}. Costs 1 vacancy open
// (repeats the same day are free). A refusal because the day's opens are spent returns
// ErrQuotaExhausted. A successful read that leaves remaining==0 returns the vacancy with a
// nil error; check Quota.Exhausted() before the next read.
func (c *Client) Read(ctx context.Context, vacancyID int64) (Vacancy, Quota, error) {
	env, err := c.get(ctx, c.readLim, "/api/agent/vacancies/"+strconv.FormatInt(vacancyID, 10))
	if err != nil {
		return Vacancy{}, Quota{}, err
	}
	return parseRead(env)
}

func parseRead(env envelope) (Vacancy, Quota, error) {
	var v Vacancy
	if err := json.Unmarshal(env.Data, &v); err != nil {
		return Vacancy{}, Quota{}, fmt.Errorf("hirify: decode vacancy: %w", err)
	}
	if v.VacancyID == 0 {
		v.VacancyID = v.ID
	}
	v.Raw = append(json.RawMessage(nil), env.Data...)
	var q Quota
	if len(env.Meta) > 0 {
		var m struct {
			Charged bool            `json:"charged"`
			Quota   json.RawMessage `json:"quota"`
		}
		if err := json.Unmarshal(env.Meta, &m); err == nil {
			q.Charged = m.Charged
			if len(m.Quota) > 0 && string(m.Quota) != "null" && json.Unmarshal(m.Quota, &q) == nil {
				q.Known = true
			}
		}
	}
	return v, q, nil
}

// Reveal returns how to apply (company, contacts): POST /api/agent/vacancies/{id}/reveal.
// Spends 1 scarce reveal; repeats on the same vacancy are free server-side. Never retried
// automatically: transport failures and 5xx return an error wrapping ErrOutcomeUnknown.
func (c *Client) Reveal(ctx context.Context, vacancyID int64) (json.RawMessage, error) {
	if err := c.readLim.Wait(ctx); err != nil {
		return nil, err
	}
	path := "/api/agent/vacancies/" + strconv.FormatInt(vacancyID, 10) + "/reveal"
	status, hdr, body, err := c.do(ctx, http.MethodPost, path, []byte("{}"))
	if err != nil {
		// Transport failure or context end: the request may or may not have reached the server.
		return nil, c.wrap(fmt.Errorf("%w: reveal %d: %v", ErrOutcomeUnknown, vacancyID, err))
	}
	if status >= 500 {
		ae := parseAPIError(status, hdr.Get("Retry-After"), body)
		return nil, c.wrap(fmt.Errorf("%w: reveal %d: %v", ErrOutcomeUnknown, vacancyID, ae))
	}
	env, err := c.decodeEnvelope(status, hdr, body)
	if err != nil {
		return nil, err
	}
	return env.Data, nil
}

// Account returns account status and daily allowances: GET /api/agent/me.
func (c *Client) Account(ctx context.Context) (Account, error) {
	env, err := c.get(ctx, c.readLim, "/api/agent/me")
	if err != nil {
		return Account{}, err
	}
	return parseAccount(env)
}

func parseAccount(env envelope) (Account, error) {
	a := Account{Raw: append(json.RawMessage(nil), env.Data...)}
	var d struct {
		Quota map[string]json.RawMessage `json:"quota"`
	}
	if err := json.Unmarshal(env.Data, &d); err != nil {
		return Account{}, fmt.Errorf("hirify: decode account: %w", err)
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
	a.Read = pick("read", "vacancy_opens")
	a.Reveal = pick("reveal", "contact_reveals", "reveals")
	a.Apply = pick("apply", "applications")
	a.Requests = pick("requests", "data_requests")
	return a, nil
}

// get performs a GET with rate limiting and retries (429 non-quota honoring Retry-After,
// 5xx and transport errors with exponential backoff).
func (c *Client) get(ctx context.Context, lim *rate.Limiter, path string) (envelope, error) {
	var lastErr error
	for attempt := 1; attempt <= c.maxAttempts; attempt++ {
		if err := lim.Wait(ctx); err != nil {
			return envelope{}, err
		}
		status, hdr, body, err := c.do(ctx, http.MethodGet, path, nil)
		var wait time.Duration
		if err != nil {
			if ctx.Err() != nil {
				return envelope{}, ctx.Err()
			}
			lastErr = c.wrap(fmt.Errorf("hirify: GET %s: %v", stripQuery(path), err))
			wait = c.backoff(attempt)
		} else {
			env, derr := c.decodeEnvelope(status, hdr, body)
			if derr == nil {
				return env, nil
			}
			lastErr = derr
			var ae *APIError
			if !errors.As(derr, &ae) {
				return envelope{}, derr
			}
			switch {
			case errors.Is(ae, ErrQuotaExhausted):
				return envelope{}, derr
			case ae.Status == http.StatusTooManyRequests:
				wait = ae.RetryAfter
				if wait <= 0 {
					wait = c.backoff(attempt)
				}
			case ae.Status >= 500:
				wait = c.backoff(attempt)
			default:
				return envelope{}, derr
			}
		}
		if attempt == c.maxAttempts {
			break
		}
		wait = min(wait, maxRetryWait)
		c.logger.WarnContext(ctx, "hirify retry", "path", stripQuery(path), "attempt", attempt, "wait", wait.String(), "err", lastErr.Error())
		if err := c.sleep(ctx, wait); err != nil {
			return envelope{}, err
		}
	}
	return envelope{}, lastErr
}

func (c *Client) backoff(attempt int) time.Duration {
	d := c.baseBackoff << (attempt - 1)
	return min(d, maxRetryWait)
}

func stripQuery(p string) string {
	if i := strings.IndexByte(p, '?'); i >= 0 {
		return p[:i]
	}
	return p
}

func (c *Client) do(ctx context.Context, method, path string, body []byte) (int, http.Header, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rd)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return resp.StatusCode, resp.Header, nil, err
	}
	return resp.StatusCode, resp.Header, b, nil
}

// decodeEnvelope turns a response into an envelope or a (redacted) *APIError.
func (c *Client) decodeEnvelope(status int, hdr http.Header, body []byte) (envelope, error) {
	if status < 200 || status > 299 {
		return envelope{}, c.redactAPI(parseAPIError(status, hdr.Get("Retry-After"), body))
	}
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return envelope{}, c.wrap(fmt.Errorf("hirify: decode response (HTTP %d): %w", status, err))
	}
	if env.OK != nil && !*env.OK {
		return envelope{}, c.redactAPI(parseAPIError(status, hdr.Get("Retry-After"), body))
	}
	return env, nil
}

func (c *Client) redactAPI(e *APIError) error {
	e.Message = redact(e.Message, c.key)
	e.Code = redact(e.Code, c.key)
	return e
}

func (c *Client) wrap(err error) error {
	if err == nil || c.key == "" || !strings.Contains(err.Error(), c.key) {
		return err
	}
	// Unwrap skips the unredacted wrapper so its text cannot leak via errors.Unwrap.
	return &redactedError{msg: redact(err.Error(), c.key), err: errors.Unwrap(err)}
}
