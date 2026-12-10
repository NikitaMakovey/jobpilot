package cvrender

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/ledongthuc/pdf"
)

// ClassFile is the CV class (a modified Awesome CV, see its header) copied next to the .tex for every compile.
const ClassFile = "jobpilot-cv.cls"

// DefaultCompileTimeout bounds one tectonic run. The very first run may download the
// TeX bundle (tens of MB); later runs take a few seconds.
const DefaultCompileTimeout = 3 * time.Minute

// Compiler runs tectonic.
type Compiler struct {
	Bin     string        // TECTONIC_BIN; default "tectonic" (PATH lookup)
	Timeout time.Duration // per compile; default DefaultCompileTimeout
}

// CompileError is a failed tectonic run; Output holds the tail of its log.
type CompileError struct {
	Err    error
	Output string
}

func (e *CompileError) Error() string {
	return fmt.Sprintf("cvrender: tectonic failed: %v\n%s", e.Err, e.Output)
}

func (e *CompileError) Unwrap() error { return e.Err }

// Compile writes tex to a fresh temp dir together with ClassFile from latexDir and a
// "fonts" symlink to latexDir/fonts (copied if symlinks fail), runs
// `tectonic -X compile --untrusted cv.tex` there and returns the PDF and its page count.
// The .tex must use the relative \fontdir[fonts/] (Render's default).
func (c Compiler) Compile(ctx context.Context, tex, latexDir string) ([]byte, int, error) {
	bin := c.Bin
	if bin == "" {
		bin = "tectonic"
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultCompileTimeout
	}
	dir, err := os.MkdirTemp("", "cvrender-*")
	if err != nil {
		return nil, 0, fmt.Errorf("cvrender: temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	if err := copyFile(filepath.Join(latexDir, ClassFile), filepath.Join(dir, ClassFile)); err != nil {
		return nil, 0, fmt.Errorf("cvrender: copy class: %w", err)
	}
	if err := linkFonts(latexDir, dir); err != nil {
		return nil, 0, fmt.Errorf("cvrender: fonts: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cv.tex"), []byte(tex), 0o600); err != nil {
		return nil, 0, fmt.Errorf("cvrender: write tex: %w", err)
	}

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, "-X", "compile", "--untrusted", "cv.tex")
	cmd.Dir = dir
	cmd.WaitDelay = 5 * time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		if cctx.Err() != nil && ctx.Err() == nil {
			err = fmt.Errorf("timed out after %s: %w", timeout, err)
		} else if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		return nil, 0, &CompileError{Err: err, Output: tail(out.String(), 3000)}
	}
	data, err := os.ReadFile(filepath.Join(dir, "cv.pdf"))
	if err != nil {
		return nil, 0, &CompileError{Err: fmt.Errorf("no PDF produced: %w", err), Output: tail(out.String(), 3000)}
	}
	pages, err := PageCount(data)
	if err != nil {
		return nil, 0, err
	}
	return data, pages, nil
}

// PageCount returns the number of pages in a PDF.
func PageCount(data []byte) (pages int, err error) {
	defer func() { // the pdf package panics on some malformed input
		if r := recover(); r != nil {
			err = fmt.Errorf("cvrender: read PDF: %v", r)
		}
	}()
	r, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return 0, fmt.Errorf("cvrender: read PDF: %w", err)
	}
	n := r.NumPage()
	if n <= 0 {
		return 0, errors.New("cvrender: PDF has no pages")
	}
	return n, nil
}

// linkFonts makes dir/fonts point at latexDir/fonts.
func linkFonts(latexDir, dir string) error {
	src, err := filepath.Abs(filepath.Join(latexDir, "fonts"))
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	dst := filepath.Join(dir, "fonts")
	if err := os.Symlink(src, dst); err == nil {
		return nil
	}
	if err := os.Mkdir(dst, 0o700); err != nil {
		return err
	}
	for _, e := range entries {
		if e.Type().IsRegular() {
			if err := copyFile(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}
