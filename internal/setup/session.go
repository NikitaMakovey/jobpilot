package setup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Options configures a Session. Zero values mean defaults.
type Options struct {
	Dir         string // project root (where .env, .gitignore, config/ and resources/ live); default "."
	EnvPath     string // default <Dir>/.env
	ExamplePath string // default <Dir>/.env.example

	In  io.Reader // default os.Stdin
	Out io.Writer // default os.Stdout
	// ReadSecret reads one line without echo. nil: secrets are read like normal lines.
	ReadSecret func() (string, error)
	// Interruptible returns a context that is cancelled on Ctrl+C (used while waiting for
	// /start, so Ctrl+C falls back to manual input instead of killing the wizard).
	Interruptible func(context.Context) (context.Context, context.CancelFunc)

	API          API
	TelegramWait time.Duration // how long to wait for /start, default 3m
	NoVerify     bool          // skip all network validation
	Now          func() time.Time
	Timezone     func() string // local IANA zone detector, default DetectTimezone
}

// Session is one run of the wizard over one .env file.
type Session struct {
	opt     Options
	env     *EnvFile
	created bool
	in      *bufio.Reader
	out     io.Writer
}

// Open loads .env (or .env.example when .env is absent).
func Open(opt Options) (*Session, error) {
	if opt.Dir == "" {
		opt.Dir = "."
	}
	if opt.EnvPath == "" {
		opt.EnvPath = filepath.Join(opt.Dir, ".env")
	}
	if opt.ExamplePath == "" {
		opt.ExamplePath = filepath.Join(opt.Dir, ".env.example")
	}
	if opt.In == nil {
		opt.In = os.Stdin
	}
	if opt.Out == nil {
		opt.Out = os.Stdout
	}
	if opt.API == nil {
		opt.API = &HTTPAPI{}
	}
	if opt.TelegramWait <= 0 {
		opt.TelegramWait = 3 * time.Minute
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Timezone == nil {
		opt.Timezone = DetectTimezone
	}
	if opt.Interruptible == nil {
		opt.Interruptible = func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithCancel(ctx)
		}
	}
	env, created, err := LoadEnv(opt.EnvPath, opt.ExamplePath)
	if err != nil {
		return nil, err
	}
	return &Session{opt: opt, env: env, created: created, in: bufio.NewReader(opt.In), out: opt.Out}, nil
}

// Env exposes the loaded file (for tests and callers).
func (s *Session) Env() *EnvFile { return s.env }

// Save writes .env (0600, atomic) and makes sure git ignores it.
func (s *Session) Save() error {
	if err := s.env.Write(s.opt.EnvPath); err != nil {
		return fmt.Errorf("запись %s: %w", s.opt.EnvPath, err)
	}
	if rel, err := filepath.Rel(s.opt.Dir, s.opt.EnvPath); err == nil && !strings.HasPrefix(rel, "..") {
		if changed, err := EnsureGitignored(s.opt.Dir, filepath.ToSlash(rel)); err != nil {
			s.printf("⚠️  не смог обновить .gitignore: %v\n", err)
		} else if changed {
			s.printf("Добавил %s в .gitignore.\n", rel)
		}
	}
	return nil
}

// current returns the value of key unless it is a placeholder from .env.example.
func (s *Session) current(key string) string {
	v := s.env.Value(key)
	if IsPlaceholder(key, v) {
		return ""
	}
	return v
}

func (s *Session) path(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(s.opt.Dir, p)
}

func (s *Session) printf(format string, args ...any) { fmt.Fprintf(s.out, format, args...) }

// errSkip is returned by prompts when the user types "-".
var errSkip = errors.New("skip")

func (s *Session) readLine() (string, error) {
	line, err := s.in.ReadString('\n')
	if err != nil && (line == "" || !errors.Is(err, io.EOF)) {
		if errors.Is(err, io.EOF) {
			return "", io.ErrUnexpectedEOF
		}
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// ask prints prompt and reads a visible line.
func (s *Session) ask(prompt string) (string, error) {
	s.printf("%s", prompt)
	return s.readLine()
}

// askSecret prints prompt and reads a line without echo when possible.
func (s *Session) askSecret(prompt string) (string, error) {
	s.printf("%s", prompt)
	if s.opt.ReadSecret == nil {
		return s.readLine()
	}
	v, err := s.opt.ReadSecret()
	s.printf("\n")
	return strings.TrimSpace(v), err
}

// yes asks a yes/no question; Enter picks def.
func (s *Session) yes(prompt string, def bool) (bool, error) {
	hint := " [y/N]: "
	if def {
		hint = " [Y/n]: "
	}
	for {
		v, err := s.ask(prompt + hint)
		if err != nil {
			return false, err
		}
		switch strings.ToLower(v) {
		case "":
			return def, nil
		case "y", "yes", "д", "да":
			return true, nil
		case "n", "no", "н", "нет":
			return false, nil
		}
		s.printf("Ответь y или n.\n")
	}
}

// DetectTimezone returns the local IANA time zone name, or "UTC".
func DetectTimezone() string {
	valid := func(name string) bool {
		if name == "" || name == "Local" {
			return false
		}
		_, err := time.LoadLocation(name)
		return err == nil
	}
	if tz := strings.TrimPrefix(os.Getenv("TZ"), ":"); valid(tz) {
		return tz
	}
	for _, resolve := range []func(string) (string, error){os.Readlink, filepath.EvalSymlinks} {
		if p, err := resolve("/etc/localtime"); err == nil {
			if i := strings.Index(p, "zoneinfo/"); i >= 0 && valid(p[i+len("zoneinfo/"):]) {
				return p[i+len("zoneinfo/"):]
			}
		}
	}
	if b, err := os.ReadFile("/etc/timezone"); err == nil && valid(strings.TrimSpace(string(b))) {
		return strings.TrimSpace(string(b))
	}
	return "UTC"
}
