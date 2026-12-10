package cvrender

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

// DefaultScales is the fit loop: the reference size first, then slightly smaller fonts down
// to 0.93 (the floor used by the old Python builder). Below that the text must be cut.
var DefaultScales = []float64{1.0, 0.97, 0.95, 0.93}

// ErrTooLong: the CV is longer than one page even at the smallest font scale.
var ErrTooLong = errors.New("cvrender: CV does not fit on one page")

// TooLongError carries the page count at the smallest scale tried. errors.Is(err, ErrTooLong).
// Pages is 0 when a single role was taller than a page and TeX aborted ("Dimension too
// large"), so no PDF and no page count exist.
type TooLongError struct {
	Pages     int
	FontScale float64
}

func (e *TooLongError) Error() string {
	if e.Pages == 0 {
		return fmt.Sprintf("%v: a section is taller than a whole page (font scale %.2f)", ErrTooLong, e.FontScale)
	}
	return fmt.Sprintf("%v: %d pages at font scale %.2f", ErrTooLong, e.Pages, e.FontScale)
}

func (e *TooLongError) Is(target error) bool { return target == ErrTooLong }

// Result of a build.
type Result struct {
	Tex       string
	PDF       []byte
	Pages     int
	FontScale float64
}

// Builder renders and compiles a Document, shrinking the font until it fits on one page.
type Builder struct {
	Compiler Compiler
	LatexDir string
	Scales   []float64 // default DefaultScales
	Logger   *slog.Logger
}

// Build returns a one-page PDF. If even the smallest scale gives more than one page, it
// returns the last attempt's Result together with a *TooLongError.
func (b Builder) Build(ctx context.Context, doc Document) (Result, error) {
	scales := b.Scales
	if len(scales) == 0 {
		scales = DefaultScales
	}
	log := b.Logger
	if log == nil {
		log = slog.Default()
	}
	var res Result
	for _, s := range scales {
		tex, err := Render(doc, Options{FontScale: s})
		if err != nil {
			return Result{}, err
		}
		data, pages, err := b.Compiler.Compile(ctx, tex, b.LatexDir)
		var ce *CompileError
		if errors.As(err, &ce) && strings.Contains(ce.Output, "Dimension too large") {
			// One cventry is a single box; taller than the page, TeX gives up.
			return Result{Tex: tex, FontScale: s}, &TooLongError{FontScale: s}
		}
		if err != nil {
			return Result{}, err
		}
		res = Result{Tex: tex, PDF: data, Pages: pages, FontScale: s}
		log.DebugContext(ctx, "cvrender: compiled", "scale", s, "pages", pages, "words", doc.WordCount())
		if pages <= 1 {
			return res, nil
		}
		if pages > 2 {
			// A few percent of font size never removes a whole page; stop early.
			break
		}
	}
	return res, &TooLongError{Pages: res.Pages, FontScale: res.FontScale}
}
