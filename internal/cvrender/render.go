package cvrender

import (
	"bytes"
	"fmt"
	"strings"
	"text/template"
)

// Options control rendering.
type Options struct {
	// FontScale multiplies the body font sizes (1.0 = reference; the fit loop goes down to 0.93).
	FontScale float64
	// FontDir is written into \fontdir. Default DefaultFontDir ("fonts/"), relative to the
	// compile dir, where Compiler links LatexDir/fonts. Tectonic does not open absolute font
	// paths (its I/O is sandboxed), so the reference CV's absolute \fontdir cannot be used.
	FontDir string
}

// Base font sizes of the reference CV, in pt.
const (
	sizePosition    = 8.4
	sizeDescription = 8.6
	sizeSkillType   = 9.0
	sizeEntryTitle  = 10.0
)

type viewEntry struct {
	Title, Company, Location, Dates string
	Bullets                         []string
}

type viewSkill struct{ Category, Items string }

type viewSection struct {
	Title     string
	Paragraph string
	Bullets   []string
}

type view struct {
	PosSize, DescSize, SkillTypeSize, EntryTitleSize string
	PDFTitle, PDFAuthor, PDFKeywords                 string
	FontDir                                          string
	First, Last, Title                               string
	Address, Mobile, Email, Homepage, GitHub         string
	LinkedIn                                         string
	Summary                                          string
	Entries                                          []viewEntry
	Skills                                           []viewSkill
	SkillsNeed                                       int
	Education                                        string
	Extra                                            []viewSection
}

// The preamble is reference_cv.tex verbatim, with font sizes, metadata, fontdir and header
// fields filled in. Keep it in sync with resources/private/reference/reference_cv.tex.
const texTemplate = `\documentclass[11pt, a4paper]{jobpilot-cv}
\geometry{left=1.3cm, top=.8cm, right=1.3cm, bottom=1.0cm, footskip=.5cm}
\usepackage{needspace}
\makeatletter
% ATS-friendly text layer: Roboto body, no small caps, no icons, no hyphenation.
\newfontfamily\atsbody[Path=\@fontdir, UprightFont=*-Regular, ItalicFont=*-Italic, BoldFont=*-Medium, BoldItalicFont=*-MediumItalic]{Roboto}
\newfontfamily\atsbodylight[Path=\@fontdir, UprightFont=*-Light, ItalicFont=*-LightItalic, BoldFont=*-Medium, BoldItalicFont=*-MediumItalic]{Roboto}
\renewcommand*{\bodyfont}{\atsbody}
\renewcommand*{\bodyfontlight}{\atsbodylight}
\renewcommand*{\headerpositionstyle}[1]{{"{{"}}\fontsize{ {{- .PosSize -}} }{1em}\bodyfont\color{awesome} #1}}
\renewcommand*{\entrypositionstyle}[1]{{"{{"}}\fontsize{ {{- .PosSize -}} }{1em}\bodyfont\color{graytext} #1}}
\renewcommand*{\entrytitlestyle}[1]{{"{{"}}\fontsize{ {{- .EntryTitleSize -}} }{1em}\bodyfont\bfseries\color{darktext} #1}}
\renewcommand*{\descriptionstyle}[1]{{"{{"}}\fontsize{ {{- .DescSize -}} }{1em}\bodyfontlight\upshape\color{text} #1}}
\renewcommand*{\paragraphstyle}{\fontsize{ {{- .DescSize -}} }{1em}\bodyfontlight\upshape\color{text}}
\renewcommand*{\skillsetstyle}[1]{{"{{"}}\fontsize{ {{- .DescSize -}} }{1em}\bodyfontlight\color{text} #1}}
\renewcommand*{\skilltypestyle}[1]{{"{{"}}\fontsize{ {{- .SkillTypeSize -}} }{1em}\bodyfont\bfseries\color{darktext} #1}}
\hyphenpenalty=10000
\exhyphenpenalty=10000
\hypersetup{pdftitle={ {{- .PDFTitle -}} }, pdfauthor={ {{- .PDFAuthor -}} }, pdfsubject={CV}, pdfkeywords={ {{- .PDFKeywords -}} }}
\makeatother
% Skills table with fixed column widths, so long lines wrap instead of running off the page.
\renewenvironment{cvskills}{\vspace{\acvSectionContentTopSkip}\vspace{-2.0mm}\begin{center}\setlength\tabcolsep{1ex}\setlength{\extrarowheight}{0pt}\begin{tabular*}{\textwidth}{@{\extracolsep{\fill}} R{\textwidth * \real{0.21}} L{\textwidth * \real{0.76}}}}{\end{tabular*}\end{center}}
\renewcommand{\acvSectionTopSkip}{1.2mm}
\renewcommand{\acvSectionContentTopSkip}{1.5mm}
\fontdir[ {{- .FontDir -}} ]
\definecolor{awesome}{HTML}{4F46E5}
\setbool{acvSectionColorHighlight}{true}
\renewcommand{\acvHeaderSocialSep}{\quad\textbar\quad}
\renewcommand*{\faMobile}{}
\renewcommand*{\faEnvelope}{}
\renewcommand*{\faLinkedinSquare}{}
\renewcommand*{\faGithubSquare}{}
\renewcommand*{\faHome}{}
\renewcommand*{\acvHeaderIconSep}{}
\name{ {{- .First -}} }{ {{- .Last -}} }
\position{ {{- .Title -}} }
{{- if .Address}}
\address{ {{- .Address -}} }
{{- end}}
{{- if .Mobile}}
\mobile{ {{- .Mobile -}} }
{{- end}}
{{- if .Email}}
\email{ {{- .Email -}} }
{{- end}}
{{- if .Homepage}}
\homepage{ {{- .Homepage -}} }
{{- end}}
{{- if .GitHub}}
\github{ {{- .GitHub -}} }
{{- end}}
{{- if .LinkedIn}}
\linkedin{ {{- .LinkedIn -}} }
{{- end}}
\begin{document}
\makecvheader[C]
{{if .Summary}}
\needspace{6\baselineskip}
\cvsection{Summary}

\begin{cvparagraph}
{{.Summary}}
\end{cvparagraph}
{{end}}
\needspace{6\baselineskip}
\cvsection{Experience}

\begin{cventries}
{{- range .Entries}}
\cventry
  { {{- .Title -}} }
  { {{- .Company -}} }
  { {{- .Location -}} }
  { {{- .Dates -}} }
  {
{{- if .Bullets}}
    \begin{cvitems}
{{- range .Bullets}}
      \item { {{- . -}} }
{{- end}}
    \end{cvitems}
{{- end}}
  }
{{end}}
\end{cventries}
{{if .Skills}}
\needspace{ {{- .SkillsNeed -}} \baselineskip}
\cvsection{Skills}

\begin{cvskills}
{{- range .Skills}}
\cvskill{ {{- .Category -}} }{ {{- .Items -}} }
{{- end}}
\end{cvskills}
{{end}}
{{- if .Education}}
\needspace{6\baselineskip}
\cvsection{Education}

\begin{cvparagraph}
{{.Education}}
\end{cvparagraph}
{{end}}
{{- range .Extra}}
\needspace{6\baselineskip}
\cvsection{ {{- .Title -}} }

\begin{cvparagraph}
{{- if .Paragraph}}
{{.Paragraph}}
{{- end}}
{{- if .Bullets}}
\begin{cvitems}
{{- range .Bullets}}
\item { {{- . -}} }
{{- end}}
\end{cvitems}
{{- end}}
\end{cvparagraph}
{{end}}
\end{document}
`

var tmpl = template.Must(template.New("cv").Parse(texTemplate))

// DefaultFontDir is the \fontdir used when Options.FontDir is empty.
const DefaultFontDir = "fonts/"

func pt(base, scale float64) string { return fmt.Sprintf("%.2fpt", base*scale) }

// Render produces the LaTeX source for doc. The document must be valid (see Validate);
// contact fields are normalized here as well.
func Render(doc Document, opts Options) (string, error) {
	doc.NormalizeContacts()
	if err := doc.Validate(); err != nil {
		return "", err
	}
	scale := opts.FontScale
	if scale <= 0 {
		scale = 1.0
	}
	fontDir := opts.FontDir
	if fontDir == "" {
		fontDir = DefaultFontDir
	}
	if strings.ContainsAny(fontDir, " \t\n{}%#\\$&^~[]") {
		return "", fmt.Errorf("cvrender: font dir %q contains characters LaTeX cannot take in a path", fontDir)
	}
	if !strings.HasSuffix(fontDir, "/") {
		fontDir += "/"
	}
	first, last, _ := strings.Cut(strings.Join(strings.Fields(doc.Name), " "), " ")

	v := view{
		PosSize:        pt(sizePosition, scale),
		DescSize:       pt(sizeDescription, scale),
		SkillTypeSize:  pt(sizeSkillType, scale),
		EntryTitleSize: pt(sizeEntryTitle, scale),
		PDFTitle:       plainMeta(doc.Name + " - " + doc.TitleLine + " - CV"),
		PDFAuthor:      Escape(doc.Name),
		PDFKeywords:    Escape(strings.Join(nonEmpty(doc.Keywords), ", ")),
		FontDir:        fontDir,
		First:          Escape(first),
		Last:           Escape(last),
		Title:          escapeTitle(doc.TitleLine),
		Address:        escapeLocation(doc.Location),
		Mobile:         Escape(doc.Phone),
		Email:          doc.Email,
		Homepage:       doc.Website,
		GitHub:         doc.GitHub,
		LinkedIn:       doc.LinkedIn,
		Summary:        EscapeParagraphs(doc.Summary),
	}
	for _, e := range doc.Experience {
		company := strings.TrimSpace(e.Company)
		if t := strings.TrimSpace(e.CompanyTagline); t != "" {
			company += " — " + t
		}
		ve := viewEntry{Title: Escape(e.Title), Company: Escape(company), Location: Escape(e.Location), Dates: Escape(e.Dates)}
		for _, b := range e.Bullets {
			if s := Escape(b); s != "" {
				ve.Bullets = append(ve.Bullets, s)
			}
		}
		v.Entries = append(v.Entries, ve)
	}
	for _, s := range doc.Skills {
		v.Skills = append(v.Skills, viewSkill{Category: Escape(s.Category), Items: Escape(strings.Join(nonEmpty(s.Items), ", "))})
	}
	v.SkillsNeed = len(v.Skills) + 4
	var edu []string
	for _, e := range doc.Education {
		left := strings.Join(nonEmpty([]string{e.Institution, e.Location}), ", ")
		right := strings.Join(nonEmpty([]string{e.Degree, e.Dates}), ", ")
		line := left
		if right != "" {
			line += " — " + right
		}
		edu = append(edu, Escape(line))
	}
	v.Education = strings.Join(edu, "\n\n")
	for _, x := range doc.Extra {
		vs := viewSection{Title: Escape(x.Title), Paragraph: EscapeParagraphs(x.Text)}
		for _, b := range x.Bullets {
			if s := Escape(b); s != "" {
				vs.Bullets = append(vs.Bullets, s)
			}
		}
		if vs.Paragraph == "" && len(vs.Bullets) == 0 {
			continue
		}
		v.Extra = append(v.Extra, vs)
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, v); err != nil {
		return "", fmt.Errorf("cvrender: template: %w", err)
	}
	return buf.String(), nil
}

func nonEmpty(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}
