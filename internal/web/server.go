// Package web serves the public CV download links, the admin apply-queue page and /healthz.
//
// Routes:
//
//	GET  /healthz                    database ping; 200 "ok" or 503
//	GET  /cv/{token}/{filename}      public PDF for cv_versions.public_token (no auth: the token is the secret)
//	GET  /queue                      basic auth; apply queue + deferrals as an HTML page
//	POST /queue/{id}/applied         basic auth; mark an apply_queue row applied
//	POST /queue/{id}/dropped         basic auth; mark an apply_queue row dropped
//	POST /queue/{id}/todo            basic auth; move it back to todo
package web

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Server holds the dependencies of the HTTP handlers.
type Server struct {
	Pool          *pgxpool.Pool
	StorageDir    string // root directory of generated PDFs (cv_versions.pdf_path is resolved inside it)
	PublicBaseURL string // e.g. https://jobs.example.com; "" => relative links on the queue page
	AdminUser     string // basic auth for /queue; both empty => /queue is disabled (503)
	AdminPassword string
	Logger        *slog.Logger
}

// Handler returns the routed handler with security headers applied.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /cv/{token}/{filename}", s.handleCV)
	mux.Handle("GET /queue", s.requireAdmin(http.HandlerFunc(s.handleQueue)))

	// Basic-auth credentials are sent by the browser automatically, so state-changing
	// POSTs are guarded against cross-site requests (Sec-Fetch-Site / Origin checks).
	cop := http.NewCrossOriginProtection()
	mux.Handle("POST /queue/{id}/{status}", s.requireAdmin(cop.Handler(http.HandlerFunc(s.handleSetStatus))))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/queue", http.StatusFound)
	})
	return securityHeaders(mux)
}

func (s *Server) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer") // never leak CV tokens via Referer
		h.Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := s.Pool.Ping(ctx); err != nil {
		s.log().Warn("web: healthz: db ping failed", "err", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("db unavailable\n"))
		return
	}
	_, _ = w.Write([]byte("ok\n"))
}

// maxTokenLen bounds the token we bother looking up.
const maxTokenLen = 256

func (s *Server) handleCV(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	filename := r.PathValue("filename")
	if token == "" || len(token) > maxTokenLen || filename == "" {
		http.NotFound(w, r)
		return
	}
	var pdfPath string
	err := s.Pool.QueryRow(r.Context(),
		`SELECT pdf_path FROM cv_versions WHERE public_token = $1`, token).Scan(&pdfPath)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.log().Error("web: cv lookup", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if filename != filepath.Base(pdfPath) {
		http.NotFound(w, r)
		return
	}
	f, err := openInStorage(s.StorageDir, pdfPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errOutsideStorage) {
			s.log().Error("web: cv open", "err", err)
		} else {
			s.log().Warn("web: cv file unavailable", "err", err)
		}
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/pdf")
	h.Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": filename}))
	h.Set("Cache-Control", "private, max-age=300")
	h.Set("X-Robots-Tag", "noindex, nofollow")
	http.ServeContent(w, r, filename, st.ModTime(), f)
}

var errOutsideStorage = errors.New("path outside storage dir")

// openInStorage opens p (relative to storageDir, or absolute but inside it) without
// allowing escapes via "..", absolute paths elsewhere, or symlinks (os.Root).
func openInStorage(storageDir, p string) (*os.File, error) {
	if storageDir == "" {
		return nil, errors.New("storage dir not configured")
	}
	rootAbs, err := filepath.Abs(storageDir)
	if err != nil {
		return nil, err
	}
	rel := p
	if filepath.IsAbs(p) {
		rel, err = filepath.Rel(rootAbs, filepath.Clean(p))
		if err != nil {
			return nil, errOutsideStorage
		}
	}
	rel = filepath.Clean(rel)
	if rel == "." || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("%w: %q", errOutsideStorage, p)
	}
	root, err := os.OpenRoot(rootAbs)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// requireAdmin enforces HTTP basic auth with constant-time comparison.
func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.AdminUser == "" || s.AdminPassword == "" {
			http.Error(w, "admin page disabled: set ADMIN_USER and ADMIN_PASSWORD", http.StatusServiceUnavailable)
			return
		}
		u, p, ok := r.BasicAuth()
		if !ok || !credentialsMatch(u, p, s.AdminUser, s.AdminPassword) {
			w.Header().Set("WWW-Authenticate", `Basic realm="jobpilot", charset="UTF-8"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// credentialsMatch compares hashes so neither content nor length leaks through timing.
func credentialsMatch(user, pass, wantUser, wantPass string) bool {
	hu, hwu := sha256.Sum256([]byte(user)), sha256.Sum256([]byte(wantUser))
	hp, hwp := sha256.Sum256([]byte(pass)), sha256.Sum256([]byte(wantPass))
	uOK := subtle.ConstantTimeCompare(hu[:], hwu[:])
	pOK := subtle.ConstantTimeCompare(hp[:], hwp[:])
	return uOK&pOK == 1
}

func (s *Server) handleSetStatus(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	status := r.PathValue("status")
	var q string
	switch status {
	case "applied":
		q = `UPDATE apply_queue SET status = 'applied', applied_at = COALESCE(applied_at, now()) WHERE id = $1`
	case "dropped":
		q = `UPDATE apply_queue SET status = 'dropped' WHERE id = $1`
	case "todo":
		q = `UPDATE apply_queue SET status = 'todo', applied_at = NULL WHERE id = $1`
	default:
		http.NotFound(w, r)
		return
	}
	tag, err := s.Pool.Exec(r.Context(), q, id)
	if err != nil {
		s.log().Error("web: set queue status", "id", id, "status", status, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if tag.RowsAffected() == 0 {
		http.NotFound(w, r)
		return
	}
	s.log().Info("web: queue item updated", "id", id, "status", status)
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ok":true,"id":%d,"status":%q}`, id, status)
		return
	}
	http.Redirect(w, r, "/queue", http.StatusSeeOther)
}
