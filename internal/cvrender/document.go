// Package cvrender turns a structured CV (Document) into an awesome-cv LaTeX one-pager that
// reproduces resources/private/reference/reference_cv.tex, compiles it with tectonic and
// checks the page count. Claude never writes LaTeX: it fills a Document, and every string is
// escaped here, so any text compiles.
package cvrender

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// Document is the structured CV. It is the JSON Claude returns (see Schema) and the content
// stored in cv_versions.content.
type Document struct {
	Name       string         `json:"name"`               // "Alex Example": first word = first name
	TitleLine  string         `json:"title_line"`         // target role line under the name
	Location   string         `json:"location,omitempty"` // "Lisbon, Portugal (UTC+0) · Remote"; " · " separates parts
	Phone      string         `json:"phone,omitempty"`    // "+1 555 010 0000"
	Email      string         `json:"email,omitempty"`    // "name@example.com"
	LinkedIn   string         `json:"linkedin,omitempty"` // handle or linkedin.com/in/<handle> URL
	Website    string         `json:"website,omitempty"`  // "example.com" (scheme optional)
	GitHub     string         `json:"github,omitempty"`   // handle or github.com/<handle> URL
	Summary    string         `json:"summary,omitempty"`  // paragraph(s); a blank line starts a new paragraph
	Experience []Experience   `json:"experience"`
	Skills     []SkillGroup   `json:"skills,omitempty"`
	Education  []Education    `json:"education,omitempty"`
	Extra      []ExtraSection `json:"extra_sections,omitempty"` // rendered after Education
	Keywords   []string       `json:"keywords,omitempty"`       // PDF metadata only
}

// Experience is one role.
type Experience struct {
	Title          string   `json:"title"`
	Company        string   `json:"company"`
	CompanyTagline string   `json:"company_tagline,omitempty"` // rendered as "Company — tagline"
	Location       string   `json:"location,omitempty"`
	Dates          string   `json:"dates"` // "Aug 2025 – Present"
	Bullets        []string `json:"bullets,omitempty"`
}

// SkillGroup is one row of the skills table.
type SkillGroup struct {
	Category string   `json:"category"`
	Items    []string `json:"items"`
}

// Education is one line of the education section.
type Education struct {
	Institution string `json:"institution"`
	Location    string `json:"location,omitempty"`
	Degree      string `json:"degree,omitempty"`
	Dates       string `json:"dates,omitempty"`
}

// ExtraSection is an optional section (e.g. "Languages"): a paragraph and/or bullets.
type ExtraSection struct {
	Title   string   `json:"title"`
	Text    string   `json:"text,omitempty"`
	Bullets []string `json:"bullets,omitempty"`
}

var (
	reEmail   = regexp.MustCompile(`^[A-Za-z0-9.+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}$`)
	reHandle  = regexp.MustCompile(`^[A-Za-z0-9\-]+$`)
	reWebsite = regexp.MustCompile(`^[A-Za-z0-9.\-]+\.[A-Za-z]{2,}(/[A-Za-z0-9.\-/]*)?$`)
)

// NormalizeContacts strips URL decoration from LinkedIn/GitHub/website (scheme, www., profile
// prefixes, trailing slash) and trims every contact field. It does not validate.
func (d *Document) NormalizeContacts() {
	d.Name = strings.TrimSpace(d.Name)
	d.Phone = strings.TrimSpace(d.Phone)
	d.Email = strings.TrimPrefix(strings.TrimSpace(d.Email), "mailto:")
	d.LinkedIn = handleOf(d.LinkedIn, "linkedin.com/in/")
	d.GitHub = handleOf(d.GitHub, "github.com/")
	w := stripScheme(strings.TrimSpace(d.Website))
	d.Website = strings.TrimSuffix(w, "/")
}

func stripScheme(s string) string {
	for _, p := range []string{"https://", "http://"} {
		if len(s) >= len(p) && strings.EqualFold(s[:len(p)], p) {
			s = s[len(p):]
		}
	}
	return strings.TrimPrefix(s, "www.")
}

func handleOf(s, prefix string) string {
	s = stripScheme(strings.TrimSpace(s))
	if i := strings.Index(strings.ToLower(s), prefix); i >= 0 {
		s = s[i+len(prefix):]
	}
	s = strings.TrimPrefix(s, "@")
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	return s
}

// ValidationError lists everything wrong with a Document.
type ValidationError struct{ Problems []string }

func (e *ValidationError) Error() string {
	return "cvrender: invalid document: " + strings.Join(e.Problems, "; ")
}

// Validate checks required fields and that contact fields (which go into \href URLs and
// cannot be LaTeX-escaped) contain only safe characters. Call NormalizeContacts first.
func (d *Document) Validate() error {
	var p []string
	blank := func(s string) bool { return strings.TrimSpace(s) == "" }
	if blank(d.Name) {
		p = append(p, "name is empty")
	}
	if blank(d.TitleLine) {
		p = append(p, "title_line is empty")
	}
	if len(d.Experience) == 0 {
		p = append(p, "experience is empty")
	}
	for i, e := range d.Experience {
		if blank(e.Title) || blank(e.Company) || blank(e.Dates) {
			p = append(p, fmt.Sprintf("experience[%d]: title, company and dates are required", i))
		}
	}
	for i, s := range d.Skills {
		if blank(s.Category) || len(s.Items) == 0 {
			p = append(p, fmt.Sprintf("skills[%d]: category and items are required", i))
		}
	}
	for i, e := range d.Education {
		if blank(e.Institution) {
			p = append(p, fmt.Sprintf("education[%d]: institution is required", i))
		}
	}
	for i, x := range d.Extra {
		if blank(x.Title) {
			p = append(p, fmt.Sprintf("extra_sections[%d]: title is required", i))
		}
	}
	if d.Email != "" && !reEmail.MatchString(d.Email) {
		p = append(p, fmt.Sprintf("email %q has unsupported characters", d.Email))
	}
	if d.LinkedIn != "" && !reHandle.MatchString(d.LinkedIn) {
		p = append(p, fmt.Sprintf("linkedin handle %q has unsupported characters", d.LinkedIn))
	}
	if d.GitHub != "" && !reHandle.MatchString(d.GitHub) {
		p = append(p, fmt.Sprintf("github handle %q has unsupported characters", d.GitHub))
	}
	if d.Website != "" && !reWebsite.MatchString(d.Website) {
		p = append(p, fmt.Sprintf("website %q has unsupported characters", d.Website))
	}
	if len(p) > 0 {
		return &ValidationError{Problems: p}
	}
	return nil
}

// IsValidationError reports whether err is (or wraps) a *ValidationError.
func IsValidationError(err error) bool {
	var v *ValidationError
	return errors.As(err, &v)
}

// FileName is the PDF file name built from the person's name: "Alex Example" ->
// "Alex_Example_CV.pdf". Only ASCII letters, digits and '-' survive.
func (d *Document) FileName() string {
	var b strings.Builder
	for _, w := range strings.Fields(d.Name) {
		var part strings.Builder
		for _, r := range w {
			if r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-') {
				part.WriteRune(r)
			}
		}
		if part.Len() == 0 {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('_')
		}
		b.WriteString(part.String())
	}
	if b.Len() == 0 {
		return "CV.pdf"
	}
	return b.String() + "_CV.pdf"
}

// WordCount counts the visible words of the CV body (summary, roles, skills, education,
// extras), roughly what the one-page budget of ~600-650 words refers to.
func (d *Document) WordCount() int {
	n := len(strings.Fields(d.Summary))
	for _, e := range d.Experience {
		n += len(strings.Fields(e.Title + " " + e.Company + " " + e.CompanyTagline + " " + e.Location + " " + e.Dates))
		for _, b := range e.Bullets {
			n += len(strings.Fields(b))
		}
	}
	for _, s := range d.Skills {
		n += len(strings.Fields(s.Category + " " + strings.Join(s.Items, " ")))
	}
	for _, e := range d.Education {
		n += len(strings.Fields(e.Institution + " " + e.Location + " " + e.Degree + " " + e.Dates))
	}
	for _, x := range d.Extra {
		n += len(strings.Fields(x.Title + " " + x.Text))
		for _, b := range x.Bullets {
			n += len(strings.Fields(b))
		}
	}
	return n
}

// Schema is the JSON schema of Document, used as the input schema of Claude's output tool.
func Schema() map[string]any {
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	strs := func(desc string) map[string]any {
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
	}
	obj := func(props map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name":       str("Full name exactly as in the master CV, first name first."),
			"title_line": str("Target role line under the name, mirroring the vacancy title where true (e.g. 'Senior Software Engineer — Backend (Go)'). Not a held title."),
			"location":   str("Location line, parts separated by ' · ' (e.g. 'Berlin, Germany (UTC+1) · Remote'). Empty string to omit."),
			"phone":      str("Phone from the master CV."),
			"email":      str("Email from the master CV."),
			"linkedin":   str("LinkedIn handle only (the part after linkedin.com/in/)."),
			"website":    str("Personal website domain without scheme, or empty."),
			"github":     str("GitHub handle, or empty."),
			"summary":    str("Summary paragraph, 40-80 words, plain text."),
			"experience": map[string]any{
				"type":        "array",
				"description": "All roles, newest first, real titles and dates from the master CV.",
				"items": obj(map[string]any{
					"title":           str("Real job title from the master CV."),
					"company":         str("Full company name with legal suffix where the master CV has one."),
					"company_tagline": str("Short company description, e.g. 'Logistics SaaS for delivery fleets'."),
					"location":        str("Role location, e.g. 'Remote' or 'Berlin, Germany'."),
					"dates":           str("'Mon YYYY – Mon YYYY' or 'Mon YYYY – Present' (en dash)."),
					"bullets":         strs("Achievement bullets, plain text, one idea each, at most two lines."),
				}, "title", "company", "dates", "bullets"),
			},
			"skills": map[string]any{
				"type":        "array",
				"description": "5-7 skill category rows, the vacancy's stack first.",
				"items": obj(map[string]any{
					"category": str("Category label, e.g. 'Languages'."),
					"items":    strs("Skills in this category, only ones present in the master CV."),
				}, "category", "items"),
			},
			"education": map[string]any{
				"type": "array",
				"items": obj(map[string]any{
					"institution": str("Institution name."),
					"location":    str("City, country, or empty."),
					"degree":      str("Degree and field."),
					"dates":       str("Years, or empty."),
				}, "institution", "degree"),
			},
			"extra_sections": map[string]any{
				"type":        "array",
				"description": "Optional extra sections after Education (rarely needed; never 'Projects').",
				"items": obj(map[string]any{
					"title":   str("Section heading."),
					"text":    str("Paragraph text, or empty."),
					"bullets": strs("Bullets, or empty."),
				}, "title"),
			},
			"keywords": strs("Vacancy keywords that the CV truthfully covers (PDF metadata only)."),
		},
		"required":             []string{"name", "title_line", "summary", "experience", "skills", "education"},
		"additionalProperties": false,
	}
}
