package hirify

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrQuotaExhausted: a daily allowance (vacancy opens, reveals, applications or requests) is spent.
	// Do not retry until the next UTC day.
	ErrQuotaExhausted = errors.New("hirify: daily allowance exhausted")
	// ErrOutcomeUnknown: a metered/mutating call (reveal) may or may not have succeeded.
	// Never repeat blindly; check state first (a repeat reveal of the same vacancy is free).
	ErrOutcomeUnknown = errors.New("hirify: outcome unknown")
	// ErrNotFound: the vacancy does not exist (404).
	ErrNotFound = errors.New("hirify: not found")
	// ErrUnauthorized: the key was rejected (401) or lacks permission (403 without allowance wording).
	ErrUnauthorized = errors.New("hirify: unauthorized")
	// ErrRateLimited: 429 burst limit still hit after all retries.
	ErrRateLimited = errors.New("hirify: rate limited")
)

// APIError is a non-2xx (or ok:false) answer from Hirify. Messages are redacted of the API key.
type APIError struct {
	Status     int
	Code       string
	Message    string
	RetryAfter time.Duration // from Retry-After header or the error body, 0 if none
	kind       error         // one of the sentinels above, or nil
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("hirify: HTTP %d", e.Status)
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

func (e *APIError) Unwrap() error { return e.kind }

// errorBody covers the shapes Hirify uses: {"ok":false,"error":{"code","message","retry_after"}},
// {"error":"text"}, {"message":"text","code":"..."}.
type errorBody struct {
	Error      json.RawMessage `json:"error"`
	Code       string          `json:"code"`
	Message    string          `json:"message"`
	RetryAfter json.Number     `json:"retry_after"`
}

type errorObj struct {
	Code       string      `json:"code"`
	Message    string      `json:"message"`
	RetryAfter json.Number `json:"retry_after"`
	Type       string      `json:"type"`
}

var secondsRe = regexp.MustCompile(`(\d+)\s*(?:s\b|sec|second)`)

// parseAPIError builds an APIError from status, Retry-After header and body.
func parseAPIError(status int, retryAfterHeader string, body []byte) *APIError {
	e := &APIError{Status: status}
	var b errorBody
	if json.Unmarshal(body, &b) == nil {
		e.Code, e.Message = b.Code, b.Message
		ra := b.RetryAfter
		if len(b.Error) > 0 && string(b.Error) != "null" {
			var o errorObj
			var s string
			if json.Unmarshal(b.Error, &o) == nil {
				if o.Code == "" {
					o.Code = o.Type
				}
				if o.Code != "" {
					e.Code = o.Code
				}
				if o.Message != "" {
					e.Message = o.Message
				}
				if o.RetryAfter != "" {
					ra = o.RetryAfter
				}
			} else if json.Unmarshal(b.Error, &s) == nil && s != "" {
				e.Message = s
			}
		}
		if ra != "" {
			if f, err := ra.Float64(); err == nil && f > 0 {
				e.RetryAfter = time.Duration(f * float64(time.Second))
			}
		}
	} else if len(body) > 0 {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 300 {
			msg = msg[:300] + "..."
		}
		e.Message = msg
	}
	if d := parseRetryAfter(retryAfterHeader); d > 0 {
		e.RetryAfter = d
	}
	if e.RetryAfter == 0 && status == 429 {
		if m := secondsRe.FindStringSubmatch(strings.ToLower(e.Message)); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				e.RetryAfter = time.Duration(n) * time.Second
			}
		}
	}
	e.kind = classify(status, e.Code, e.Message)
	return e
}

func parseRetryAfter(h string) time.Duration {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0
	}
	if n, err := strconv.ParseFloat(h, 64); err == nil && n > 0 {
		return time.Duration(n * float64(time.Second))
	}
	if t, err := time.Parse(time.RFC1123, h); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// quotaWords mark a daily-allowance refusal (as opposed to a short burst rate limit).
var quotaWords = []string{"allowance", "quota", "exhausted", "today", "daily", "no reveals left", "reveals left"}

func isQuotaText(code, msg string) bool {
	s := strings.ToLower(code + " " + msg)
	for _, w := range quotaWords {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

func classify(status int, code, msg string) error {
	lc := strings.ToLower(code)
	switch {
	case lc == "outcome_unknown":
		return ErrOutcomeUnknown
	case (status == 429 || status == 403 || status == 402) && isQuotaText(code, msg):
		return ErrQuotaExhausted
	case status == 429:
		return ErrRateLimited
	case status == 401 || status == 403:
		return ErrUnauthorized
	case status == 404:
		return ErrNotFound
	}
	return nil
}

// redactedError hides the API key in an error's text while keeping errors.Is/As working.
type redactedError struct {
	msg string
	err error
}

func (r *redactedError) Error() string { return r.msg }
func (r *redactedError) Unwrap() error { return r.err }

func redact(s, key string) string {
	if key == "" {
		return s
	}
	return strings.ReplaceAll(s, key, "[REDACTED]")
}
