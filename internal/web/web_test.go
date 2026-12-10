package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCredentialsMatch(t *testing.T) {
	tests := []struct {
		name, u, p string
		want       bool
	}{
		{"exact", "admin", "s3cret", true},
		{"wrong pass", "admin", "s3cre", false},
		{"wrong user", "Admin", "s3cret", false},
		{"empty", "", "", false},
		{"swapped", "s3cret", "admin", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := credentialsMatch(tt.u, tt.p, "admin", "s3cret"); got != tt.want {
				t.Fatalf("got %v want %v", got, tt.want)
			}
		})
	}
}

func TestFlattenContacts(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want []Contact
	}{
		{"null", `null`, nil},
		{"empty", ``, nil},
		{"invalid", `{x`, []Contact{{Key: "raw", Value: `{x`}}},
		{"flat sorted", `{"telegram":"@hr_anna","email":"hr@acme.io","note":"","n":3}`, []Contact{
			{Key: "email", Value: "hr@acme.io", Href: "mailto:hr@acme.io"},
			{Key: "n", Value: "3"},
			{Key: "telegram", Value: "@hr_anna", Href: "https://t.me/hr_anna"},
		}},
		{"nested", `{"contacts":[{"type":"url","value":"https://acme.io/jobs/1"},{"type":"x","value":"javascript:alert(1)"}],"x":null}`, []Contact{
			{Key: "contacts[0].type", Value: "url"},
			{Key: "contacts[0].value", Value: "https://acme.io/jobs/1", Href: "https://acme.io/jobs/1"},
			{Key: "contacts[1].type", Value: "x"},
			{Key: "contacts[1].value", Value: "javascript:alert(1)"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FlattenContacts([]byte(tt.raw))
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %#v\nwant %#v", got, tt.want)
			}
		})
	}
}

func TestContactHref(t *testing.T) {
	tests := map[string]string{
		"https://t.me/foo":      "https://t.me/foo",
		"HTTP://acme.io":        "http://acme.io",
		"@handle":               "https://t.me/handle",
		"@":                     "",
		"@bad handle":           "",
		"a@b.co":                "mailto:a@b.co",
		"a@b":                   "",
		"javascript:alert(1)":   "",
		"mailto:x@y.z?subject=": "",
		"+1 555 0100":           "",
	}
	for in, want := range tests {
		if got := contactHref(in); got != want {
			t.Errorf("contactHref(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCVURL(t *testing.T) {
	tests := []struct{ base, token, file, want string }{
		{"https://jobs.example.com/", "abc", "Alex_Example_CV.pdf", "https://jobs.example.com/cv/abc/Alex_Example_CV.pdf"},
		{"", "a/b", "x y.pdf", "/cv/a%2Fb/x%20y.pdf"},
	}
	for _, tt := range tests {
		if got := CVURL(tt.base, tt.token, tt.file); got != tt.want {
			t.Errorf("CVURL(%q,%q,%q) = %q, want %q", tt.base, tt.token, tt.file, got, tt.want)
		}
	}
}

func TestOpenInStorage(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(root, "cv", "12"), 0o755))
	must(t, os.WriteFile(filepath.Join(root, "cv", "12", "a.pdf"), []byte("%PDF"), 0o644))
	must(t, os.WriteFile(filepath.Join(outside, "secret.pdf"), []byte("nope"), 0o644))
	// A symlink inside storage that points outside must not be followed out of the root.
	if err := os.Symlink(filepath.Join(outside, "secret.pdf"), filepath.Join(root, "link.pdf")); err != nil {
		t.Logf("symlink unsupported: %v", err)
	}

	tests := []struct {
		name string
		path string
		ok   bool
	}{
		{"relative", "cv/12/a.pdf", true},
		{"absolute inside", filepath.Join(root, "cv", "12", "a.pdf"), true},
		{"dotdot", "../" + filepath.Base(outside) + "/secret.pdf", false},
		{"inner dotdot escaping", "cv/../../x.pdf", false},
		{"absolute outside", filepath.Join(outside, "secret.pdf"), false},
		{"root itself", ".", false},
		{"missing", "cv/12/missing.pdf", false},
		{"symlink escape", "link.pdf", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := openInStorage(root, tt.path)
			if f != nil {
				f.Close()
			}
			if (err == nil) != tt.ok {
				t.Fatalf("openInStorage(%q) err=%v, want ok=%v", tt.path, err, tt.ok)
			}
		})
	}
	if _, err := openInStorage("", "a.pdf"); err == nil {
		t.Fatal("empty storage dir must fail")
	}
}

func TestRequireAdminWithoutDB(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	tests := []struct {
		name       string
		user, pass string // configured
		reqU, reqP string
		setAuth    bool
		want       int
	}{
		{"disabled", "", "", "a", "b", true, http.StatusServiceUnavailable},
		{"no auth", "admin", "pw", "", "", false, http.StatusUnauthorized},
		{"bad auth", "admin", "pw", "admin", "x", true, http.StatusUnauthorized},
		{"good auth", "admin", "pw", "admin", "pw", true, http.StatusTeapot},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{AdminUser: tt.user, AdminPassword: tt.pass}
			req := httptest.NewRequest(http.MethodGet, "/queue", nil)
			if tt.setAuth {
				req.SetBasicAuth(tt.reqU, tt.reqP)
			}
			rec := httptest.NewRecorder()
			s.requireAdmin(ok).ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Fatalf("code %d want %d", rec.Code, tt.want)
			}
			if tt.want == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") == "" {
				t.Fatal("missing WWW-Authenticate")
			}
		})
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
