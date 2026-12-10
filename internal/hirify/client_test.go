package hirify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "hk_secret_TESTKEY_123"

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type sleepRec struct {
	mu    sync.Mutex
	waits []time.Duration
}

func (s *sleepRec) sleep(_ context.Context, d time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waits = append(s.waits, d)
	return nil
}

func newTestClient(t *testing.T, h http.HandlerFunc) (*Client, *sleepRec) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	sr := &sleepRec{}
	c := New(srv.URL+"/", testKey,
		WithRateLimits(1000, 1000),
		WithLogger(slog.New(slog.NewJSONHandler(io.Discard, nil))))
	c.sleep = sr.sleep
	return c, sr
}

func TestSearchParsesFixture(t *testing.T) {
	body := fixture(t, "search.json")
	var gotQuery, gotAuth, gotPath string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotQuery, gotAuth, gotPath = r.URL.RawQuery, r.Header.Get("Authorization"), r.URL.Path
		w.Write(body)
	})
	p, err := c.Search(context.Background(), map[string]string{
		"skills":          "go",
		"specializations": "backend_dev",
		"excluded_grade":  "trainee,junior,middle",
		"period":          "day",
	}, 2, 50)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/agent/vacancies" {
		t.Errorf("path = %q", gotPath)
	}
	if gotAuth != "Bearer "+testKey {
		t.Errorf("auth header = %q", gotAuth)
	}
	wantQ := "excluded_grade=trainee,junior,middle&period=day&skills=go&specializations=backend_dev&page=2&per_page=50"
	if gotQuery != wantQ {
		t.Errorf("query\n got %s\nwant %s", gotQuery, wantQ)
	}
	if p.Total != 30 || p.Page != 1 || p.PerPage != 3 || p.LastPage != 10 || p.Mode != "compact" {
		t.Errorf("meta = %+v", p)
	}
	if len(p.Cards) != 3 {
		t.Fatalf("cards = %d", len(p.Cards))
	}
	c0 := p.Cards[0]
	if c0.VacancyID != 900001 || c0.Slug != "900001-senior-backend-engineer-fleet-platform" ||
		c0.Title != "Senior Backend Engineer (Fleet Platform)" {
		t.Errorf("card0 = %+v", c0)
	}
	if c0.RemoteType != "europe" || c0.VacancyLanguage != "en" || c0.EnglishLevel != "b2" ||
		len(c0.WorkFormat) != 1 || c0.WorkFormat[0] != "remote" || c0.CompanyMasked || c0.CanApplyDirectly ||
		c0.HasApplied || c0.InTracker {
		t.Errorf("card0 fields = %+v", c0)
	}
	if len(c0.Skills) != 12 || c0.Skills[1] != "go" || len(c0.Grades) != 1 || c0.Grades[0] != "senior" {
		t.Errorf("card0 skills/grades = %v %v", c0.Skills, c0.Grades)
	}
	if len(c0.Regions) != 2 || c0.Regions[0].Code != "netherlands" || c0.Regions[0].NameEn != "Netherlands" {
		t.Errorf("regions = %+v", c0.Regions)
	}
	if len(c0.Cities) != 3 || c0.Cities[0] != "amsterdam" {
		t.Errorf("cities = %v", c0.Cities)
	}
	if len(c0.Specializations) != 1 || c0.Specializations[0].Code != "backend_dev" {
		t.Errorf("specs = %+v", c0.Specializations)
	}
	if string(c0.Salary) != "null" {
		t.Errorf("salary raw = %s", c0.Salary)
	}
	var raw map[string]any
	if err := json.Unmarshal(c0.Raw, &raw); err != nil || raw["slug"] != c0.Slug {
		t.Errorf("raw not preserved: %v %v", err, raw["slug"])
	}
}

func TestReadParsesFixture(t *testing.T) {
	body := fixture(t, "read.json")
	var gotPath string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Write(body)
	})
	v, q, err := c.Read(context.Background(), 900003)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/agent/vacancies/900003" {
		t.Errorf("path = %s", gotPath)
	}
	want := time.Date(2026, 12, 9, 11, 33, 22, 0, time.UTC)
	if !v.CreatedAt.Equal(want) || !v.UpdatedAt.Equal(want) {
		t.Errorf("times = %v %v", v.CreatedAt, v.UpdatedAt)
	}
	checks := []struct {
		name      string
		got, want any
	}{
		{"vacancy_id", v.VacancyID, int64(900003)},
		{"id", v.ID, int64(900003)},
		{"title", v.Title, "Senior Go Developer (Smart Greenhouses)"},
		{"original_title", v.OriginalTitle, "Senior Go Developer"},
		{"slug", v.Slug, "900003-senior-go-developer-smart-greenhouses"},
		{"url", v.URL, "https://hirify.me/jobs/900003-senior-go-developer-smart-greenhouses?utm_source=agent-api"},
		{"company", v.Company, "Acme Robotics"},
		{"remote_type", v.RemoteType, "global"},
		{"work_type", v.WorkType, "fulltime"},
		{"english_level", v.EnglishLevel, "c1"},
		{"vacancy_language", v.VacancyLanguage, "en"},
		{"description_format", v.DescriptionFormat, "text"},
		{"can_apply_directly", v.CanApplyDirectly, false},
		{"skills", len(v.Skills), 11},
		{"employee_type", strings.Join(v.EmployeeType, ","), "employment"},
		{"application_instructions", string(v.ApplicationInstructions), "null"},
		{"application_id", v.ApplicationID == nil, true},
		{"quota.action", q.Action, "vacancy_opens"},
		{"quota.limit", q.Limit, 1000},
		{"quota.used", q.Used, 1},
		{"quota.remaining", q.Remaining, 999},
		{"quota.used_by_agent", q.UsedByAgent, 1},
		{"quota.charged", q.Charged, true},
		{"quota.known", q.Known, true},
		{"quota.exhausted", q.Exhausted(), false},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
	if !strings.HasPrefix(v.Description, "Location: Remote") {
		t.Errorf("description = %.40q", v.Description)
	}
	var ss struct {
		Primary struct {
			MedianUSD int `json:"median_usd"`
		} `json:"primary"`
	}
	if err := json.Unmarshal(v.SalaryStats, &ss); err != nil || ss.Primary.MedianUSD != 150000 {
		t.Errorf("salary_stats = %v %+v", err, ss)
	}
	if !json.Valid(v.Raw) || !strings.Contains(string(v.Raw), `"salary_stats"`) {
		t.Errorf("raw not preserved")
	}
}

func TestQuotaExhaustedOnRemainingZero(t *testing.T) {
	q := Quota{Known: true, Limit: 1000, Used: 1000, Remaining: 0}
	if !q.Exhausted() {
		t.Error("expected exhausted")
	}
	if (Quota{}).Exhausted() {
		t.Error("unknown quota must not be exhausted")
	}
}

func TestGetRetries(t *testing.T) {
	tests := []struct {
		name       string
		responses  []func(w http.ResponseWriter)
		wantErr    error
		wantCalls  int32
		wantWaits  []time.Duration
		wantAnyErr bool
	}{
		{
			name: "429 retry-after header then ok",
			responses: []func(w http.ResponseWriter){
				func(w http.ResponseWriter) {
					w.Header().Set("Retry-After", "7")
					w.WriteHeader(429)
					w.Write([]byte(`{"ok":false,"error":{"code":"rate_limited","message":"too many requests in a short time"}}`))
				},
				okRead,
			},
			wantCalls: 2,
			wantWaits: []time.Duration{7 * time.Second},
		},
		{
			name: "429 retry_after in body",
			responses: []func(w http.ResponseWriter){
				func(w http.ResponseWriter) {
					w.WriteHeader(429)
					w.Write([]byte(`{"ok":false,"error":{"code":"rate_limited","message":"slow down","retry_after":3}}`))
				},
				okRead,
			},
			wantCalls: 2,
			wantWaits: []time.Duration{3 * time.Second},
		},
		{
			name: "429 seconds named in message",
			responses: []func(w http.ResponseWriter){
				func(w http.ResponseWriter) {
					w.WriteHeader(429)
					w.Write([]byte(`{"ok":false,"error":{"message":"too many requests in a short time, wait 12 seconds"}}`))
				},
				okRead,
			},
			wantCalls: 2,
			wantWaits: []time.Duration{12 * time.Second},
		},
		{
			name: "5xx backoff then ok",
			responses: []func(w http.ResponseWriter){
				status(502, `bad gateway`),
				status(503, `{"ok":false,"error":{"message":"something went wrong on our side"}}`),
				okRead,
			},
			wantCalls: 3,
			wantWaits: []time.Duration{time.Second, 2 * time.Second},
		},
		{
			name: "daily allowance 429 not retried",
			responses: []func(w http.ResponseWriter){
				status(429, `{"ok":false,"error":{"code":"vacancy_read_allowance_exhausted","message":"you have opened as many vacancies today as the daily allowance covers."}}`),
			},
			wantErr:   ErrQuotaExhausted,
			wantCalls: 1,
		},
		{
			name: "daily allowance 403 message only",
			responses: []func(w http.ResponseWriter){
				status(403, `{"ok":false,"error":{"message":"you have opened as many vacancies today as the daily allowance covers."}}`),
			},
			wantErr:   ErrQuotaExhausted,
			wantCalls: 1,
		},
		{
			name:      "404 not retried",
			responses: []func(w http.ResponseWriter){status(404, `{"ok":false,"error":{"code":"not_found","message":"there is no vacancy with that slug."}}`)},
			wantErr:   ErrNotFound,
			wantCalls: 1,
		},
		{
			name:      "401",
			responses: []func(w http.ResponseWriter){status(401, `{"ok":false,"error":{"code":"unauthenticated","message":"the key was not accepted"}}`)},
			wantErr:   ErrUnauthorized,
			wantCalls: 1,
		},
		{
			name: "persistent 429 gives up",
			responses: []func(w http.ResponseWriter){
				status(429, `{"error":"too many requests in a short time"}`),
				status(429, `{"error":"too many requests in a short time"}`),
				status(429, `{"error":"too many requests in a short time"}`),
			},
			wantErr:   ErrRateLimited,
			wantCalls: 3,
			wantWaits: []time.Duration{time.Second, 2 * time.Second},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			c, sr := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				tt.responses[min(int(n), len(tt.responses))-1](w)
			})
			c.maxAttempts = 3
			_, _, err := c.Read(context.Background(), 900003)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatalf("unexpected err %v", err)
			}
			if calls.Load() != tt.wantCalls {
				t.Errorf("calls = %d, want %d", calls.Load(), tt.wantCalls)
			}
			if len(sr.waits) != len(tt.wantWaits) {
				t.Fatalf("waits = %v, want %v", sr.waits, tt.wantWaits)
			}
			for i := range sr.waits {
				if sr.waits[i] != tt.wantWaits[i] {
					t.Errorf("wait[%d] = %v, want %v", i, sr.waits[i], tt.wantWaits[i])
				}
			}
		})
	}
}

var readFixture, _ = os.ReadFile("testdata/read.json")

func okRead(w http.ResponseWriter) { w.Write(readFixture) }

func status(code int, body string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(code)
		w.Write([]byte(body))
	}
}

func TestRevealNeverRetried(t *testing.T) {
	tests := []struct {
		name    string
		handler func(w http.ResponseWriter)
		wantErr error
		wantRaw string
	}{
		{"ok", status(200, `{"ok":true,"data":{"company":"Acme Robotics","contacts":[{"type":"email","value":"jobs@example.com"}]}}`), nil, `{"company":"Acme Robotics","contacts":[{"type":"email","value":"jobs@example.com"}]}`},
		{"5xx is outcome unknown", status(500, `{"ok":false,"error":{"message":"something went wrong on our side"}}`), ErrOutcomeUnknown, ""},
		{"explicit outcome_unknown", status(409, `{"ok":false,"error":{"code":"outcome_unknown","message":"may have succeeded"}}`), ErrOutcomeUnknown, ""},
		{"no reveals left", status(429, `{"ok":false,"error":{"code":"contact_reveal_allowance","message":"you have no reveals left right now"}}`), ErrQuotaExhausted, ""},
		{"burst 429 not retried", status(429, `{"ok":false,"error":{"message":"too many requests in a short time"}}`), ErrRateLimited, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			var method, path string
			c, sr := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				method, path = r.Method, r.URL.Path
				tt.handler(w)
			})
			raw, err := c.Reveal(context.Background(), 42)
			if calls.Load() != 1 || len(sr.waits) != 0 {
				t.Fatalf("calls=%d waits=%v: reveal must never be retried", calls.Load(), sr.waits)
			}
			if method != http.MethodPost || path != "/api/agent/vacancies/42/reveal" {
				t.Errorf("request = %s %s", method, path)
			}
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil || string(raw) != tt.wantRaw {
				t.Fatalf("raw = %s err = %v", raw, err)
			}
		})
	}
}

func TestRevealTransportErrorIsOutcomeUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		conn.Close()
	}))
	defer srv.Close()
	c := New(srv.URL, testKey, WithRateLimits(1000, 1000))
	_, err := c.Reveal(context.Background(), 1)
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("err = %v", err)
	}
}

func TestAccount(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/me" {
			t.Errorf("path %s", r.URL.Path)
		}
		w.Write([]byte(`{"ok":true,"data":{"plan":"pro","quota":{"read":{"limit":1000,"used":10,"remaining":990},"reveal":{"limit":200,"used":2,"remaining":198},"apply":{"limit":50,"used":0,"remaining":50},"requests":{"limit":5000,"used":100,"remaining":4900}}}}`))
	})
	a, err := c.Account(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if a.Read.Remaining != 990 || a.Reveal.Limit != 200 || a.Apply.Remaining != 50 || a.Requests.Used != 100 || !a.Read.Known {
		t.Errorf("account = %+v", a)
	}
	if !strings.Contains(string(a.Raw), `"plan":"pro"`) {
		t.Errorf("raw = %s", a.Raw)
	}
}

func TestKeyRedacted(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		w.Write([]byte(`{"ok":false,"error":{"code":"bad","message":"invalid key ` + testKey + `"}}`))
	})
	_, _, err := c.Read(context.Background(), 1)
	if err == nil || strings.Contains(err.Error(), testKey) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("err = %v", err)
	}
	// Transport errors go through wrap too.
	e := c.wrap(errors.New("dial failed for " + testKey))
	if strings.Contains(e.Error(), testKey) {
		t.Fatalf("wrap leaked: %v", e)
	}
	if u := errors.Unwrap(e); u != nil && strings.Contains(u.Error(), testKey) {
		t.Fatalf("unwrap leaked: %v", u)
	}
}

func TestEncodeFilters(t *testing.T) {
	tests := []struct {
		in   map[string]string
		want string
	}{
		{nil, ""},
		{map[string]string{"skills": "go,docker"}, "skills=go,docker"},
		{map[string]string{"search": `"Product Engineer" -manager`, "a": "1"}, "a=1&search=%22Product+Engineer%22+-manager"},
		{map[string]string{"b": "x&y=z", "a": "c,d"}, "a=c,d&b=x%26y%3Dz"},
	}
	for _, tt := range tests {
		if got := EncodeFilters(tt.in); got != tt.want {
			t.Errorf("EncodeFilters(%v) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestParseAPIErrorShapes(t *testing.T) {
	tests := []struct {
		status   int
		header   string
		body     string
		code     string
		msg      string
		retry    time.Duration
		sentinel error
	}{
		{429, "", `{"error":{"code":"x","message":"m","retry_after":2.5}}`, "x", "m", 2500 * time.Millisecond, ErrRateLimited},
		{429, "4", `{"error":"too many"}`, "", "too many", 4 * time.Second, ErrRateLimited},
		{403, "", `{"message":"no access (403)","code":"forbidden"}`, "forbidden", "no access (403)", 0, ErrUnauthorized},
		{429, "", `{"error":{"code":"daily_limit","message":"x"}}`, "daily_limit", "x", 0, ErrQuotaExhausted},
		{500, "", `<html>oops</html>`, "", "<html>oops</html>", 0, nil},
	}
	for _, tt := range tests {
		e := parseAPIError(tt.status, tt.header, []byte(tt.body))
		if e.Code != tt.code || e.Message != tt.msg || e.RetryAfter != tt.retry || !errors.Is(e, tt.sentinel) && tt.sentinel != nil {
			t.Errorf("%s => %+v", tt.body, e)
		}
		if tt.sentinel == nil && e.Unwrap() != nil {
			t.Errorf("%s => unexpected sentinel %v", tt.body, e.Unwrap())
		}
	}
}

func TestRateLimiterPacesSearch(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Write([]byte(`{"ok":true,"data":[],"meta":{"page":1,"total":0,"last_page":1}}`))
	}))
	defer srv.Close()
	c := New(srv.URL, testKey, WithRateLimits(20, 100)) // 20/s => 3 calls take >= ~100ms
	start := time.Now()
	for range 3 {
		if _, err := c.Search(context.Background(), nil, 1, 10); err != nil {
			t.Fatal(err)
		}
	}
	if el := time.Since(start); el < 90*time.Millisecond {
		t.Errorf("3 searches at 20/s took %v; limiter not applied", el)
	}
}
