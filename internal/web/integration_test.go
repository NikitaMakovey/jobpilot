package web_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jobpilot/internal/testpg"
	"jobpilot/internal/web"
)

type fixture struct {
	pool    *pgxpool.Pool
	storage string
	srv     *httptest.Server
	queueID int64
	pdf     []byte
}

func setup(t *testing.T) *fixture {
	t.Helper()
	pool := testpg.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	storage := t.TempDir()
	pdf := []byte("%PDF-1.7\n% fake pdf body\n%%EOF\n")
	if err := os.MkdirAll(filepath.Join(storage, "cv", "1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storage, "cv", "1", "Alex_Example_CV.pdf"), pdf, 0o644); err != nil {
		t.Fatal(err)
	}
	// A file outside storage that a malicious pdf_path would try to reach.
	if err := os.WriteFile(filepath.Join(filepath.Dir(storage), "outside.pdf"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	var v1, v2, v3 int64
	ins := `INSERT INTO vacancies (idempotency_key, hirify_id, slug, title, company, url, card, contacts, status)
	        VALUES ($1, $2, $3, $4, $5, $6, '{}', $7, $8) RETURNING id`
	if err := pool.QueryRow(ctx, ins, "hirify:1", 1, "go-dev", "Senior Go <script>alert(1)</script>", "Acme & Co",
		"https://hirify.me/vacancy/go-dev", `{"telegram":"@hr_anna","email":"hr@acme.io"}`, "accepted").Scan(&v1); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, ins, "hirify:2", 2, "x", "Traversal job", nil, nil, nil, "accepted").Scan(&v2); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, ins, "hirify:3", 3, "y", "Deferred job", "Globex", "https://hirify.me/vacancy/y", nil, "deferred").Scan(&v3); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO matches (vacancy_id, score, approved, verdict, summary, model) VALUES ($1, 87, true, 'strong fit', 's', 'm'), ($2, 64, true, 'ok', 's', 'm')`, v1, v3)

	cv := `INSERT INTO cv_versions (vacancy_id, version, content, tex, pdf_path, pages, public_token, model)
	       VALUES ($1, $2, '{}', 'tex', $3, 1, $4, 'm') RETURNING id`
	var c1, c2, c3 int64
	if err := pool.QueryRow(ctx, cv, v1, 1, "cv/1/Alex_Example_CV.pdf", "tok-good").Scan(&c1); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, cv, v2, 1, "../outside.pdf", "tok-traversal").Scan(&c2); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, cv, v2, 2, filepath.Join(filepath.Dir(storage), "outside.pdf"), "tok-abs").Scan(&c3); err != nil {
		t.Fatal(err)
	}
	_ = c3
	var q1 int64
	if err := pool.QueryRow(ctx, `INSERT INTO apply_queue (vacancy_id, cv_version_id) VALUES ($1, $2) RETURNING id`, v1, c1).Scan(&q1); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO apply_queue (vacancy_id, cv_version_id) VALUES ($1, $2)`, v2, c2)
	var v4 int64
	if err := pool.QueryRow(ctx, ins, "hirify:4", 4, "z", "Second deferred job", nil, nil, nil, "deferred").Scan(&v4); err != nil {
		t.Fatal(err)
	}
	// v3 deferred twice: only the latest deferral is listed. v4 has an unanswered deferral.
	// v1 was deferred once and later accepted: it is not listed among deferrals.
	exec(`INSERT INTO deferrals (vacancy_id, reason, created_at) VALUES ($1, 'old reason', now() - interval '1 day'),
		($1, 'офис в Москве <b>нет</b>', now()), ($2, NULL, now()), ($3, 'was deferred, then accepted', now())`, v3, v4, v1)

	s := &web.Server{Pool: pool, StorageDir: storage, PublicBaseURL: "https://jobs.example.com", AdminUser: "admin", AdminPassword: "pw"}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &fixture{pool: pool, storage: storage, srv: ts, queueID: q1, pdf: pdf}
}

func get(t *testing.T, url string, auth bool) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if auth {
		req.SetBasicAuth("admin", "pw")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestCVDownload(t *testing.T) {
	f := setup(t)
	tests := []struct {
		name string
		path string
		code int
	}{
		{"ok", "/cv/tok-good/Alex_Example_CV.pdf", 200},
		{"wrong filename", "/cv/tok-good/other.pdf", 404},
		{"unknown token", "/cv/nope/Alex_Example_CV.pdf", 404},
		{"traversal pdf_path", "/cv/tok-traversal/outside.pdf", 404},
		{"absolute pdf_path outside", "/cv/tok-abs/outside.pdf", 404},
		{"encoded traversal in url", "/cv/tok-good/..%2F..%2Foutside.pdf", 404},
		{"no filename", "/cv/tok-good/", 404},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, body := get(t, f.srv.URL+tt.path, false)
			if resp.StatusCode != tt.code {
				t.Fatalf("code %d want %d body %q", resp.StatusCode, tt.code, body)
			}
			if tt.code != 200 {
				if strings.Contains(body, "secret") {
					t.Fatal("leaked outside file")
				}
				return
			}
			if ct := resp.Header.Get("Content-Type"); ct != "application/pdf" {
				t.Fatalf("content-type %q", ct)
			}
			if cd := resp.Header.Get("Content-Disposition"); cd != `inline; filename=Alex_Example_CV.pdf` {
				t.Fatalf("content-disposition %q", cd)
			}
			if resp.Header.Get("Referrer-Policy") != "no-referrer" {
				t.Fatal("missing Referrer-Policy")
			}
			if body != string(f.pdf) {
				t.Fatalf("body %q", body)
			}
		})
	}
}

func TestHealthz(t *testing.T) {
	f := setup(t)
	resp, body := get(t, f.srv.URL+"/healthz", false)
	if resp.StatusCode != 200 || body != "ok\n" {
		t.Fatalf("healthz %d %q", resp.StatusCode, body)
	}
	f.pool.Close()
	resp, _ = get(t, f.srv.URL+"/healthz", false)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("healthz after close %d", resp.StatusCode)
	}
}

func TestQueuePage(t *testing.T) {
	f := setup(t)
	resp, _ := get(t, f.srv.URL+"/queue", false)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated code %d", resp.StatusCode)
	}
	resp, body := get(t, f.srv.URL+"/queue", true)
	if resp.StatusCode != 200 {
		t.Fatalf("code %d", resp.StatusCode)
	}
	wants := []string{
		"Senior Go &lt;script&gt;alert(1)&lt;/script&gt;",
		"Acme &amp; Co",
		"87%",
		`href="https://jobs.example.com/cv/tok-good/Alex_Example_CV.pdf"`,
		`href="https://hirify.me/vacancy/go-dev"`,
		`href="mailto:hr@acme.io"`,
		`href="https://t.me/hr_anna"`,
		"офис в Москве &lt;b&gt;нет&lt;/b&gt;",
		"(без ответа)",
		"Deferred job",
		"64%",
		"todo: 2",
	}
	for _, w := range wants {
		if !strings.Contains(body, w) {
			t.Errorf("queue page missing %q", w)
		}
	}
	if strings.Contains(body, "<script>alert") {
		t.Error("unescaped script in page")
	}
	for _, w := range []string{"old reason", "was deferred, then accepted"} {
		if strings.Contains(body, w) {
			t.Errorf("queue page must not list %q", w)
		}
	}
}

func TestQueueSetStatus(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	post := func(path string, auth bool, hdr map[string]string) int {
		req, _ := http.NewRequest(http.MethodPost, f.srv.URL+path, nil)
		if auth {
			req.SetBasicAuth("admin", "pw")
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	status := func() (string, bool) {
		var s string
		var applied *time.Time
		if err := f.pool.QueryRow(ctx, `SELECT status, applied_at FROM apply_queue WHERE id = $1`, f.queueID).Scan(&s, &applied); err != nil {
			t.Fatal(err)
		}
		return s, applied != nil
	}
	id := func(n int64) string { return "/queue/" + strconv.FormatInt(n, 10) }

	tests := []struct {
		name        string
		path        string
		auth        bool
		hdr         map[string]string
		code        int
		wantStatus  string
		wantApplied bool
	}{
		{"no auth", id(f.queueID) + "/applied", false, nil, 401, "todo", false},
		{"cross-site", id(f.queueID) + "/applied", true, map[string]string{"Sec-Fetch-Site": "cross-site"}, 403, "todo", false},
		{"bad status", id(f.queueID) + "/hacked", true, nil, 404, "todo", false},
		{"unknown id", "/queue/999999/applied", true, nil, 404, "todo", false},
		{"applied", id(f.queueID) + "/applied", true, map[string]string{"Sec-Fetch-Site": "same-origin"}, 303, "applied", true},
		{"dropped", id(f.queueID) + "/dropped", true, nil, 303, "dropped", true},
		{"back to todo", id(f.queueID) + "/todo", true, nil, 303, "todo", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if code := post(tt.path, tt.auth, tt.hdr); code != tt.code {
				t.Fatalf("code %d want %d", code, tt.code)
			}
			s, applied := status()
			if s != tt.wantStatus || applied != tt.wantApplied {
				t.Fatalf("status %s applied %v; want %s %v", s, applied, tt.wantStatus, tt.wantApplied)
			}
		})
	}
}
