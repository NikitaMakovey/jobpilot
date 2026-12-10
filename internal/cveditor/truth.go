package cveditor

import (
	"fmt"
	"strings"
	"unicode"

	"jobpilot/internal/cvrender"
)

// truthWarnings is a cheap guard against invented roles: every company's first word and every
// role's start and end dates must occur in the master CV (dashes, case and spacing ignored).
// It only produces log warnings: the prompt carries the real rules and wording may differ.
func truthWarnings(doc cvrender.Document, master string) []string {
	if master == "" {
		return nil
	}
	m := normalizeFact(master)
	var out []string
	for _, e := range doc.Experience {
		if w := firstWord(e.Company); w != "" && !strings.Contains(m, normalizeFact(w)) {
			out = append(out, fmt.Sprintf("company %q", e.Company))
		}
		for _, d := range splitDates(e.Dates) {
			if !strings.Contains(m, normalizeFact(d)) {
				out = append(out, fmt.Sprintf("date %q of %q", d, e.Company))
			}
		}
	}
	return out
}

func firstWord(s string) string {
	f := strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || r == ',' || r == '(' || r == ')' })
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

// splitDates turns "Aug 2025 – Present" into ["Aug 2025"] and "Jun 2021 - Mar 2024" into
// ["Jun 2021", "Mar 2024"] ("Present"/"Now" are not checked).
func splitDates(s string) []string {
	s = strings.NewReplacer("—", "-", "–", "-").Replace(s)
	var out []string
	for _, p := range strings.Split(s, "-") {
		p = strings.TrimSpace(p)
		switch strings.ToLower(p) {
		case "", "present", "now", "current":
			continue
		}
		out = append(out, p)
	}
	return out
}

func normalizeFact(s string) string {
	s = strings.NewReplacer("—", "-", "–", "-").Replace(strings.ToLower(s))
	return strings.Join(strings.Fields(s), " ")
}
