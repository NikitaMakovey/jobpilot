// Package setup implements the credentials wizard behind cmd/setup: an interactive
// step-by-step flow, a batch import from a KEY=VALUE file and a readiness check.
// It edits .env in place (keeping comments, order and unknown keys), validates every
// credential against the live service and never prints a secret in full.
package setup

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// KV is one KEY=VALUE pair.
type KV struct {
	Key   string
	Value string
}

// envLine is one physical line of an env file. Lines that were never Set keep raw verbatim.
type envLine struct {
	raw   string
	key   string // "" for comments, blanks and unparsable lines
	value string
}

// EnvFile is an env file that round-trips: unchanged lines are written back byte for byte.
type EnvFile struct {
	lines   []envLine
	example []envLine // .env.example, used to place new keys and copy their comments
}

var (
	batchKeyRe  = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	kvRe        = regexp.MustCompile(`^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=(.*)$`)
	commentKVRe = regexp.MustCompile(`^\s*#\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)=`)
)

// ParseEnv parses env file content. It never fails: lines it cannot read are kept as-is.
func ParseEnv(content string) *EnvFile {
	return &EnvFile{lines: parseLines(content)}
}

func parseLines(content string) []envLine {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	content = strings.TrimSuffix(content, "\n")
	if content == "" {
		return nil
	}
	parts := strings.Split(content, "\n")
	out := make([]envLine, 0, len(parts))
	for _, raw := range parts {
		l := envLine{raw: raw}
		if m := kvRe.FindStringSubmatch(raw); m != nil {
			if v, err := parseValue(m[2]); err == nil {
				l.key, l.value = m[1], v
			}
		}
		out = append(out, l)
	}
	return out
}

// LoadEnv reads path; if it does not exist it starts from examplePath (when present).
// The example is also remembered to place keys that are missing from the file.
// created reports that the file did not exist yet.
func LoadEnv(path, examplePath string) (f *EnvFile, created bool, err error) {
	var example []envLine
	if examplePath != "" {
		b, err := os.ReadFile(examplePath)
		switch {
		case err == nil:
			example = parseLines(string(b))
		case !errors.Is(err, os.ErrNotExist):
			return nil, false, fmt.Errorf("read %s: %w", examplePath, err)
		}
	}
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		f = ParseEnv(string(b))
	case errors.Is(err, os.ErrNotExist):
		created = true
		f = &EnvFile{lines: append([]envLine(nil), example...)}
	default:
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	f.example = example
	return f, created, nil
}

// Get returns the value of the last assignment of key.
func (f *EnvFile) Get(key string) (string, bool) {
	for i := len(f.lines) - 1; i >= 0; i-- {
		if f.lines[i].key == key {
			return f.lines[i].value, true
		}
	}
	return "", false
}

// Value is Get without the presence flag.
func (f *EnvFile) Value(key string) string {
	v, _ := f.Get(key)
	return v
}

// Keys returns the assigned keys in file order (each once).
func (f *EnvFile) Keys() []string {
	seen := map[string]bool{}
	var keys []string
	for _, l := range f.lines {
		if l.key != "" && !seen[l.key] {
			seen[l.key] = true
			keys = append(keys, l.key)
		}
	}
	return keys
}

// Set assigns key. An existing assignment is rewritten in place (all of them, if repeated);
// a commented-out "# KEY=" line is uncommented; otherwise the key is inserted after the
// nearest preceding key of .env.example together with its comment lines, or appended.
func (f *EnvFile) Set(key, value string) {
	line := envLine{raw: key + "=" + quoteValue(value), key: key, value: value}
	found := false
	for i := range f.lines {
		if f.lines[i].key == key {
			f.lines[i] = line
			found = true
		}
	}
	if found {
		return
	}
	for i := range f.lines {
		if m := commentKVRe.FindStringSubmatch(f.lines[i].raw); m != nil && m[1] == key {
			f.lines[i] = line
			return
		}
	}
	block := append(f.exampleComments(key), line)
	if at := f.insertionPoint(key); at >= 0 {
		rest := append([]envLine(nil), f.lines[at:]...)
		f.lines = append(append(f.lines[:at], block...), rest...)
		return
	}
	if n := len(f.lines); n > 0 && strings.TrimSpace(f.lines[n-1].raw) != "" && len(block) > 1 {
		f.lines = append(f.lines, envLine{})
	}
	f.lines = append(f.lines, block...)
}

// insertionPoint is the index right after the last line of the nearest key that precedes
// key in .env.example and exists in f; -1 if there is none.
func (f *EnvFile) insertionPoint(key string) int {
	idx := -1
	for i, l := range f.example {
		if l.key == key {
			idx = i
			break
		}
	}
	if idx < 0 {
		return -1
	}
	for i := idx - 1; i >= 0; i-- {
		prev := f.example[i].key
		if prev == "" {
			continue
		}
		for j := len(f.lines) - 1; j >= 0; j-- {
			if f.lines[j].key == prev {
				return j + 1
			}
		}
	}
	return -1
}

// exampleComments returns the comment lines directly above key in .env.example.
func (f *EnvFile) exampleComments(key string) []envLine {
	for i, l := range f.example {
		if l.key != key {
			continue
		}
		start := i
		for start > 0 && strings.HasPrefix(strings.TrimSpace(f.example[start-1].raw), "#") &&
			commentKVRe.FindStringSubmatch(f.example[start-1].raw) == nil {
			start--
		}
		// Section banners ("#### Telegram ####") belong to the section, not to the key.
		for start < i && strings.Contains(f.example[start].raw, "####") {
			start++
		}
		return append([]envLine(nil), f.example[start:i]...)
	}
	return nil
}

// Bytes renders the file.
func (f *EnvFile) Bytes() []byte {
	var b bytes.Buffer
	for _, l := range f.lines {
		b.WriteString(l.raw)
		b.WriteByte('\n')
	}
	return b.Bytes()
}

// Write saves the file atomically (temp file + rename) with mode 0600.
func (f *EnvFile) Write(path string) error {
	return writeAtomic(path, f.Bytes(), 0o600)
}

func writeAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name) // no-op after a successful rename
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	return os.Chmod(path, perm)
}

// parseValue reads the right-hand side of KEY=: 'single' (literal), "double" (with \" \\ \n
// \$ escapes) or bare (trimmed, " #comment" removed).
func parseValue(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	switch s[0] {
	case '\'':
		end := strings.IndexByte(s[1:], '\'')
		if end < 0 {
			return "", errors.New("unterminated single quote")
		}
		return s[1 : end+1], nil
	case '"':
		var b strings.Builder
		for i := 1; i < len(s); i++ {
			c := s[i]
			switch {
			case c == '\\' && i+1 < len(s):
				i++
				switch s[i] {
				case 'n':
					b.WriteByte('\n')
				case 't':
					b.WriteByte('\t')
				default:
					b.WriteByte(s[i])
				}
			case c == '"':
				return b.String(), nil
			default:
				b.WriteByte(c)
			}
		}
		return "", errors.New("unterminated double quote")
	}
	if i := strings.Index(s, " #"); i >= 0 {
		s = s[:i]
	}
	if i := strings.Index(s, "\t#"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s), nil
}

var bareValueRe = regexp.MustCompile(`^[A-Za-z0-9_./:@%+=,?&~^-]*$`)

// quoteValue renders a value so that both docker compose (env_file) and a POSIX shell
// read it back unchanged and without interpolation.
func quoteValue(v string) string {
	if bareValueRe.MatchString(v) {
		return v
	}
	if !strings.ContainsAny(v, "'\n") {
		return "'" + v + "'"
	}
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "$", `\$`)
	return `"` + r.Replace(v) + `"`
}

// LineError is a batch input line that could not be parsed. It carries only the line
// number: the line itself may contain a secret.
type LineError struct {
	Line   int
	Reason string
}

func (e LineError) Error() string { return fmt.Sprintf("строка %d: %s", e.Line, e.Reason) }

// ParseKV reads KEY=VALUE lines for the batch mode. Blank lines and # comments are skipped;
// "export KEY=..." and quoted values are accepted. Later duplicates win.
func ParseKV(r io.Reader) ([]KV, []LineError, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	var (
		kvs  []KV
		errs []LineError
		pos  = map[string]int{}
		n    int
	)
	for sc.Scan() {
		n++
		line := strings.TrimSpace(strings.TrimPrefix(sc.Text(), "\ufeff"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := kvRe.FindStringSubmatch(line)
		// Keys follow the env convention (UPPER_CASE). Anything else — or "XYZ==", a padded
		// base64 secret pasted without KEY= — is reported by line number only.
		if m == nil || !batchKeyRe.MatchString(m[1]) || strings.HasPrefix(strings.TrimSpace(m[2]), "=") {
			errs = append(errs, LineError{Line: n, Reason: "ожидается KEY=VALUE (имя ключа заглавными буквами)"})
			continue
		}
		v, err := parseValue(m[2])
		if err != nil {
			errs = append(errs, LineError{Line: n, Reason: "кавычки не закрыты"})
			continue
		}
		if i, ok := pos[m[1]]; ok {
			kvs[i].Value = v
			continue
		}
		pos[m[1]] = len(kvs)
		kvs = append(kvs, KV{Key: m[1], Value: v})
	}
	return kvs, errs, sc.Err()
}

// gitignoreCovers reports whether the .gitignore content ignores name (a slash-separated path
// relative to the repo root). It understands the common subset: globs, a leading "/" anchor,
// basename patterns that match at any depth, trailing "/" for directories and "!" negation.
func gitignoreCovers(content, name string) bool {
	ignored := false
	parts := strings.Split(name, "/")
	for _, l := range strings.Split(content, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		neg := strings.HasPrefix(l, "!")
		pat := strings.TrimPrefix(l, "!")
		dirOnly := strings.HasSuffix(pat, "/")
		pat = strings.TrimSuffix(pat, "/")
		anchored := strings.Contains(pat, "/")
		pat = strings.TrimPrefix(pat, "/")
		match := false
		if anchored {
			// Match the pattern against the path or any parent directory of it.
			pp := strings.Count(pat, "/") + 1
			for i := pp; i <= len(parts); i++ {
				if dirOnly && i == len(parts) {
					break
				}
				if ok, _ := path.Match(pat, strings.Join(parts[:i], "/")); ok {
					match = true
					break
				}
			}
		} else {
			for i, p := range parts {
				if dirOnly && i == len(parts)-1 {
					break
				}
				if ok, _ := path.Match(pat, p); ok {
					match = true
					break
				}
			}
		}
		if match {
			ignored = !neg
		}
	}
	return ignored
}

// EnsureGitignored appends name to the .gitignore in dir unless a rule already covers it.
// It reports whether the file was changed.
func EnsureGitignored(dir, name string) (bool, error) {
	path := filepath.Join(dir, ".gitignore")
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if gitignoreCovers(string(b), name) {
		return false, nil
	}
	add := name + "\n"
	if len(b) > 0 && !bytes.HasSuffix(b, []byte("\n")) {
		add = "\n" + add
	}
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return false, err
	}
	if _, err := fh.WriteString(add); err != nil {
		fh.Close()
		return false, err
	}
	return true, fh.Close()
}
