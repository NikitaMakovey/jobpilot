package cvrender

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite golden files")

const (
	resourcesLatex = "../../assets/latex"
	referenceTex   = "../../resources/private/reference/reference_cv.tex"
)

func TestEscape(t *testing.T) {
	tests := []struct{ in, want string }{
		{"plain text", "plain text"},
		{"R&D 100% $5 #1 a_b {x}", `R\&D 100\% \$5 \#1 a\_b \{x\}`},
		{`C:\path`, `C:\textbackslash{}path`},
		{"~home ^up", `\textasciitilde{}home \textasciicircum{}up`},
		{`\textbf{x}`, `\textbackslash{}textbf\{x\}`},
		{"a--b---c", "a-{}-b-{}-{}-c"},
		{"single-dash", "single-dash"},
		{"en – em — dash", "en – em — dash"},
		{"Пример-Сити, Примерия", "Пример-Сити, Примерия"},
		{"  lots \n of\t\twhite\r\nspace  ", "lots of white space"},
		{"ctrl\x00\x07char\u200bzero", "ctrlcharzero"},
		{"a < b > c", `a \textless{} b \textgreater{} c`},
		{"`tick`", `\textasciigrave{}tick\textasciigrave{}`},
		{"no\u00a0break", "no~break"},
		{"", ""},
		{"%\\%", `\%\textbackslash{}\%`},
	}
	for _, tt := range tests {
		if got := Escape(tt.in); got != tt.want {
			t.Errorf("Escape(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestEscapeParagraphsAndHeaderParts(t *testing.T) {
	if got, want := EscapeParagraphs("one\ntwo\n\n  \nthree & four\n"), "one two\n\nthree \\& four"; got != want {
		t.Errorf("EscapeParagraphs = %q, want %q", got, want)
	}
	tests := []struct {
		fn       func(string) string
		in, want string
	}{
		{escapeTitle, "Senior Software Engineer — Backend (Go)", `Senior Software Engineer{\enskip\cdotp\enskip}Backend (Go)`},
		{escapeTitle, "Go | AI & Data", `Go{\enskip\cdotp\enskip}AI \& Data`},
		{escapeTitle, "Senior Go Engineer", "Senior Go Engineer"},
		{escapeLocation, "Lisbon, Portugal (UTC+0) · Remote", `Lisbon, Portugal (UTC+0){\enskip\cdotp\enskip}Remote`},
		{escapeLocation, "", ""},
		{plainMeta, "A — B · C", "A - B - C"},
	}
	for _, tt := range tests {
		if got := tt.fn(tt.in); got != tt.want {
			t.Errorf("%q -> %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestNormalizeAndValidate(t *testing.T) {
	base := func() Document {
		return Document{Name: "Jane Doe", TitleLine: "Engineer", Experience: []Experience{{Title: "Eng", Company: "Co", Dates: "2020 – Present"}}}
	}
	tests := []struct {
		name    string
		mod     func(*Document)
		wantErr string
		check   func(t *testing.T, d Document)
	}{
		{name: "minimal ok", mod: func(*Document) {}},
		{name: "linkedin url", mod: func(d *Document) { d.LinkedIn = "https://www.linkedin.com/in/jane-doe/" },
			check: func(t *testing.T, d Document) {
				if d.LinkedIn != "jane-doe" {
					t.Errorf("linkedin = %q", d.LinkedIn)
				}
			}},
		{name: "github url", mod: func(d *Document) { d.GitHub = "github.com/janedoe?tab=repos" },
			check: func(t *testing.T, d Document) {
				if d.GitHub != "janedoe" {
					t.Errorf("github = %q", d.GitHub)
				}
			}},
		{name: "website scheme", mod: func(d *Document) { d.Website = "HTTPS://www.jane.dev/" },
			check: func(t *testing.T, d Document) {
				if d.Website != "jane.dev" {
					t.Errorf("website = %q", d.Website)
				}
			}},
		{name: "mailto", mod: func(d *Document) { d.Email = " mailto:jane.doe+cv@example.com " },
			check: func(t *testing.T, d Document) {
				if d.Email != "jane.doe+cv@example.com" {
					t.Errorf("email = %q", d.Email)
				}
			}},
		{name: "bad email", mod: func(d *Document) { d.Email = "jane%doe@example.com" }, wantErr: "email"},
		{name: "underscore email unsupported", mod: func(d *Document) { d.Email = "jane_doe@example.com" }, wantErr: "email"},
		{name: "bad linkedin", mod: func(d *Document) { d.LinkedIn = "jane{doe}" }, wantErr: "linkedin"},
		{name: "no name", mod: func(d *Document) { d.Name = " " }, wantErr: "name is empty"},
		{name: "no title", mod: func(d *Document) { d.TitleLine = "" }, wantErr: "title_line"},
		{name: "no experience", mod: func(d *Document) { d.Experience = nil }, wantErr: "experience is empty"},
		{name: "role without dates", mod: func(d *Document) { d.Experience[0].Dates = "" }, wantErr: "experience[0]"},
		{name: "empty skill", mod: func(d *Document) { d.Skills = []SkillGroup{{Category: "Go"}} }, wantErr: "skills[0]"},
		{name: "education without institution", mod: func(d *Document) { d.Education = []Education{{Degree: "BSc"}} }, wantErr: "education[0]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := base()
			tt.mod(&d)
			d.NormalizeContacts()
			err := d.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || !IsValidationError(err) {
					t.Fatalf("error = %v, want validation error containing %q", err, tt.wantErr)
				}
			}
			if tt.check != nil {
				tt.check(t, d)
			}
		})
	}
}

func TestFileNameAndWordCount(t *testing.T) {
	tests := []struct{ name, want string }{
		{"Alex Example", "Alex_Example_CV.pdf"},
		{"  Jean-Luc   Picard ", "Jean-Luc_Picard_CV.pdf"},
		{"José O'Neil", "Jos_ONeil_CV.pdf"},
		{"Алексей", "CV.pdf"},
		{"", "CV.pdf"},
	}
	for _, tt := range tests {
		d := Document{Name: tt.name}
		if got := d.FileName(); got != tt.want {
			t.Errorf("FileName(%q) = %q, want %q", tt.name, got, tt.want)
		}
	}
	d := Document{Summary: "one two three", Experience: []Experience{{Title: "a", Company: "b", Dates: "c d", Bullets: []string{"e f"}}},
		Skills: []SkillGroup{{Category: "g", Items: []string{"h", "i j"}}}}
	if got := d.WordCount(); got != 3+4+2+4 {
		t.Errorf("WordCount = %d", got)
	}
}

func TestSchemaRequiresDocumentFields(t *testing.T) {
	s := Schema()
	props := s["properties"].(map[string]any)
	for _, k := range s["required"].([]string) {
		if _, ok := props[k]; !ok {
			t.Errorf("required %q not in properties", k)
		}
	}
	exp := props["experience"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
	for _, k := range []string{"title", "company", "company_tagline", "location", "dates", "bullets"} {
		if _, ok := exp[k]; !ok {
			t.Errorf("experience item lacks %q", k)
		}
	}
}

func normalizeFontDir(tex string) string {
	return regexp.MustCompile(`(?m)^\\fontdir\[.*\]$`).ReplaceAllString(tex, `\fontdir[FONTDIR/]`)
}

func TestRenderGolden(t *testing.T) {
	tex, err := Render(SampleDocument(), Options{FontScale: 1.0})
	if err != nil {
		t.Fatal(err)
	}
	tex = normalizeFontDir(tex)
	golden := filepath.Join("testdata", "sample.golden.tex")
	if *update {
		if err := os.WriteFile(golden, []byte(tex), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read golden (run with -update to create): %v", err)
	}
	if tex != string(want) {
		t.Errorf("render differs from %s (run go test -update to accept):\n%s", golden, firstDiff(string(want), tex))
	}
}

func TestRenderScaleAndOptionalParts(t *testing.T) {
	d := SampleDocument()
	d.Summary = ""
	d.Skills = nil
	d.Location = ""
	d.Website = "https://example.dev"
	d.Keywords = []string{"Go", "Kafka & NATS"}
	d.Extra = []ExtraSection{{Title: "Languages", Text: "English (C1), Portuguese (native)"}, {Title: "Empty"}}
	d.Experience[0].Bullets = nil
	tex, err := Render(d, Options{FontScale: 0.93})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`\fontsize{7.81pt}`, `\fontsize{8.00pt}`, `\fontsize{8.37pt}`, `\fontsize{9.30pt}`,
		`\homepage{example.dev}`, `pdfkeywords={Go, Kafka \& NATS}`,
		`\cvsection{Languages}`, "English (C1), Portuguese (native)",
	} {
		if !strings.Contains(tex, want) {
			t.Errorf("rendered tex lacks %q", want)
		}
	}
	for _, unwanted := range []string{`\cvsection{Summary}`, `\cvsection{Skills}`, `\address{`, `\cvsection{Empty}`} {
		if strings.Contains(tex, unwanted) {
			t.Errorf("rendered tex should not contain %q", unwanted)
		}
	}
	if _, err := Render(Document{}, Options{}); !IsValidationError(err) {
		t.Errorf("Render(empty) err = %v, want validation error", err)
	}
	if _, err := Render(SampleDocument(), Options{FontDir: "/tmp/with space"}); err == nil {
		t.Error("Render with a space in the font dir should fail")
	}
	if tex, _ := Render(SampleDocument(), Options{FontDir: "/abs/fonts"}); !strings.Contains(tex, `\fontdir[/abs/fonts/]`) {
		t.Error("custom FontDir not used")
	}
}

// TestRenderReproducesReference parses the private reference CV back into a Document and
// checks that Render produces the file byte for byte (except the \fontdir path). Skipped
// when resources/private is not present (it is gitignored).
func TestRenderReproducesReference(t *testing.T) {
	raw, err := os.ReadFile(referenceTex)
	if err != nil {
		t.Skipf("reference CV not available: %v", err)
	}
	// A reference written for the upstream class name still counts: the bundled class was
	// renamed to jobpilot-cv (LPPL) without layout changes.
	ref := strings.Replace(string(raw), `{awesome-cv}`, `{jobpilot-cv}`, 1)
	doc := parseReference(t, ref)
	tex, err := Render(doc, Options{FontScale: 1.0})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimRight(normalizeFontDir(ref), "\n")
	got := strings.TrimRight(normalizeFontDir(tex), "\n")
	if got != want {
		t.Errorf("render does not reproduce reference_cv.tex:\n%s", firstDiff(want, got))
	}
}

func unescape(s string) string {
	return strings.NewReplacer(`\&`, "&", `\%`, "%", `\$`, "$", `\#`, "#", `\_`, "_").Replace(s)
}

func parseReference(t *testing.T, ref string) Document {
	t.Helper()
	one := func(re string) string {
		m := regexp.MustCompile(re).FindStringSubmatch(ref)
		if m == nil {
			t.Fatalf("reference: no match for %s", re)
		}
		return unescape(m[1])
	}
	name := regexp.MustCompile(`\\name\{(.*?)\}\{(.*?)\}`).FindStringSubmatch(ref)
	d := Document{
		Name:      name[1] + " " + name[2],
		TitleLine: one(`\\position\{(.*)\}`),
		Location:  strings.ReplaceAll(one(`\\address\{(.*)\}\n`), `{\enskip\cdotp\enskip}`, " · "),
		Phone:     one(`\\mobile\{(.*)\}`),
		Email:     one(`\\email\{(.*)\}`),
		LinkedIn:  one(`\\linkedin\{(.*)\}`),
		Summary:   one(`(?s)\\cvsection\{Summary\}\n\n\\begin\{cvparagraph\}\n(.*?)\n\\end\{cvparagraph\}`),
	}
	entry := regexp.MustCompile(`(?s)\\cventry\n  \{(.*?)\}\n  \{(.*?)\}\n  \{(.*?)\}\n  \{(.*?)\}\n  \{\n(.*?)\n  \}\n`)
	item := regexp.MustCompile(`\\item \{(.*)\}`)
	for _, m := range entry.FindAllStringSubmatch(ref, -1) {
		company, tagline, _ := strings.Cut(unescape(m[2]), " — ")
		e := Experience{Title: unescape(m[1]), Company: company, CompanyTagline: tagline, Location: unescape(m[3]), Dates: unescape(m[4])}
		for _, it := range item.FindAllStringSubmatch(m[5], -1) {
			e.Bullets = append(e.Bullets, unescape(it[1]))
		}
		d.Experience = append(d.Experience, e)
	}
	for _, m := range regexp.MustCompile(`\\cvskill\{(.*?)\}\{(.*?)\}`).FindAllStringSubmatch(ref, -1) {
		d.Skills = append(d.Skills, SkillGroup{Category: unescape(m[1]), Items: strings.Split(unescape(m[2]), ", ")})
	}
	edu := one(`(?s)\\cvsection\{Education\}\n\n\\begin\{cvparagraph\}\n(.*?)\n\\end\{cvparagraph\}`)
	inst, degree, _ := strings.Cut(edu, " — ")
	d.Education = []Education{{Institution: inst, Degree: degree}}
	if len(d.Experience) == 0 || len(d.Skills) == 0 {
		t.Fatal("reference parse found no entries or skills")
	}
	return d
}

func firstDiff(want, got string) string {
	wl, gl := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := 0; i < len(wl) || i < len(gl); i++ {
		var w, g string
		if i < len(wl) {
			w = wl[i]
		}
		if i < len(gl) {
			g = gl[i]
		}
		if w != g {
			return "line " + strconv.Itoa(i+1) + ":\n  want: " + w + "\n  got:  " + g
		}
	}
	return "(no line differs)"
}

func TestPageCountRejectsGarbage(t *testing.T) {
	if _, err := PageCount([]byte("not a pdf")); err == nil {
		t.Error("PageCount(garbage) should fail")
	}
}

func TestTooLongErrorIs(t *testing.T) {
	var err error = &TooLongError{Pages: 2, FontScale: 0.93}
	if !errors.Is(err, ErrTooLong) {
		t.Error("TooLongError should match ErrTooLong")
	}
	if !strings.Contains(err.Error(), "2 pages") {
		t.Errorf("message = %q", err.Error())
	}
}

// tectonicBin returns the tectonic binary for compile tests or skips.
func tectonicBin(t *testing.T) string {
	t.Helper()
	if b := os.Getenv("TECTONIC_BIN"); b != "" {
		return b
	}
	if b, err := exec.LookPath("tectonic"); err == nil {
		return b
	}
	t.Skip("tectonic not found (set TECTONIC_BIN or put it on PATH)")
	return ""
}

func latexDirOrSkip(t *testing.T) string {
	t.Helper()
	if _, err := os.Stat(filepath.Join(resourcesLatex, ClassFile)); err != nil {
		t.Skipf("latex resources not available: %v", err)
	}
	return resourcesLatex
}

func TestCompileAndFit(t *testing.T) {
	bin := tectonicBin(t)
	latex := latexDirOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	b := Builder{Compiler: Compiler{Bin: bin, Timeout: 8 * time.Minute}, LatexDir: latex}

	t.Run("sample fits one page", func(t *testing.T) {
		d := SampleDocument()
		d.Experience[0].Bullets = append(d.Experience[0].Bullets, `Tricky text: 100% R&D, $5, #1, a_b, {x}, ~, ^, \, --, "quotes", <tags>, Пример.`)
		res, err := b.Build(ctx, d)
		if err != nil {
			t.Fatal(err)
		}
		if res.Pages != 1 || len(res.PDF) == 0 || res.FontScale != 1.0 {
			t.Fatalf("pages=%d scale=%.2f pdf=%d bytes", res.Pages, res.FontScale, len(res.PDF))
		}
		if !strings.HasPrefix(string(res.PDF), "%PDF") {
			t.Error("output is not a PDF")
		}
	})

	t.Run("overlong CV returns ErrTooLong", func(t *testing.T) {
		d := SampleDocument()
		d.Experience = append(d.Experience, d.Experience...)
		for i := range d.Experience {
			d.Experience[i].Bullets = append(d.Experience[i].Bullets, d.Experience[0].Bullets[:2]...)
		}
		res, err := b.Build(ctx, d)
		var tl *TooLongError
		if !errors.As(err, &tl) || !errors.Is(err, ErrTooLong) {
			t.Fatalf("err = %v, want TooLongError", err)
		}
		if tl.Pages < 2 || res.Pages != tl.Pages || len(res.PDF) == 0 {
			t.Fatalf("pages=%d res.pages=%d", tl.Pages, res.Pages)
		}
	})

	t.Run("TeX overflow abort returns ErrTooLong", func(t *testing.T) {
		d := SampleDocument() // this much text makes TeX abort with "Dimension too large"
		for i := range d.Experience {
			for j := 0; j < 6; j++ {
				d.Experience[i].Bullets = append(d.Experience[i].Bullets, d.Experience[0].Bullets...)
			}
		}
		_, err := b.Build(ctx, d)
		var tl *TooLongError
		if !errors.As(err, &tl) || tl.Pages != 0 {
			t.Fatalf("err = %v, want TooLongError with Pages 0", err)
		}
	})

	t.Run("broken tex gives CompileError", func(t *testing.T) {
		_, _, err := b.Compiler.Compile(ctx, `\documentclass{jobpilot-cv}\begin{document}\undefinedmacro\end{document}`, latex)
		var ce *CompileError
		if !errors.As(err, &ce) {
			t.Fatalf("err = %v, want CompileError", err)
		}
	})
}
