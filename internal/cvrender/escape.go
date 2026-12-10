package cvrender

import (
	"regexp"
	"strings"
	"unicode"
)

// Escape makes arbitrary text safe inside a LaTeX argument compiled by XeTeX (tectonic):
// the ten specials are escaped, "--" is kept literal (awesome-cv enables TeX ligatures, which
// would turn it into a dash), backticks are made literal, control and format characters are
// dropped and all whitespace (including newlines) collapses to single spaces. Unicode text
// (dashes, quotes, Cyrillic) passes through: Roboto covers it.
func Escape(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 16)
	space := false
	var prev rune
	for _, r := range s {
		if unicode.IsSpace(r) {
			if r == ' ' { // keep no-break spaces as LaTeX ties
				space = false
				b.WriteByte('~')
				prev = r
				continue
			}
			space = b.Len() > 0
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == unicode.ReplacementChar {
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
			prev = ' '
		}
		switch r {
		case '\\':
			b.WriteString(`\textbackslash{}`)
		case '&', '%', '$', '#', '_', '{', '}':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '~':
			b.WriteString(`\textasciitilde{}`)
		case '^':
			b.WriteString(`\textasciicircum{}`)
		case '`':
			b.WriteString(`\textasciigrave{}`)
		case '-':
			if prev == '-' {
				b.WriteString("{}")
			}
			b.WriteByte('-')
		case '<', '>':
			// TU-encoded Roboto has the glyphs, but write them via text commands so
			// spanish-style ligatures (!` ?`) or font quirks can never kick in.
			if r == '<' {
				b.WriteString(`\textless{}`)
			} else {
				b.WriteString(`\textgreater{}`)
			}
		default:
			b.WriteRune(r)
		}
		prev = r
	}
	return b.String()
}

var paragraphBreak = regexp.MustCompile(`\n[ \t\r\f\v]*\n`)

// EscapeParagraphs escapes text that may contain several paragraphs separated by blank lines
// and joins them with a LaTeX paragraph break.
func EscapeParagraphs(s string) string {
	parts := paragraphBreak.Split(strings.ReplaceAll(s, "\r\n", "\n"), -1)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if e := Escape(p); e != "" {
			out = append(out, e)
		}
	}
	return strings.Join(out, "\n\n")
}

var titleSep = regexp.MustCompile(`\s+[—·|]\s+`)

// escapeTitle escapes the header title line and turns " — ", " · " and " | " separators into
// the centred-dot separator used by the reference CV.
func escapeTitle(s string) string {
	parts := titleSep.Split(strings.TrimSpace(s), -1)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if e := Escape(p); e != "" {
			out = append(out, e)
		}
	}
	return strings.Join(out, `{\enskip\cdotp\enskip}`)
}

var locationSep = regexp.MustCompile(`\s*·\s*`)

// escapeLocation escapes the header location line, splitting it on "·".
func escapeLocation(s string) string {
	parts := locationSep.Split(strings.TrimSpace(s), -1)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if e := Escape(p); e != "" {
			out = append(out, e)
		}
	}
	return strings.Join(out, `{\enskip\cdotp\enskip}`)
}

// plainMeta renders text for PDF metadata (hypersetup): separators become hyphens.
func plainMeta(s string) string {
	s = strings.NewReplacer("—", "-", "–", "-", "·", "-", "|", "-").Replace(s)
	return Escape(s)
}
