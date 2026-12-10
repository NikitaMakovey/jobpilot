# latex-warmup

Used only at Docker build time to pre-fill the tectonic package cache
(`TECTONIC_CACHE_DIR`), so CV compilation at runtime needs no network.

- `warmup.tex` uses the same preamble/packages as the CV renderer (`internal/cvrender`),
  with fictional placeholder data.
- The class file and fonts are NOT duplicated here: the Docker warmup stage copies them from
  `assets/latex/` (jobpilot-cv.cls, a modified Awesome CV, LPPL v1.3c; Roboto, Apache 2.0 — see `assets/latex/README.md`)
  next to `warmup.tex` before compiling.

Local check without Docker (from the repo root):

    d=$(mktemp -d) && cp -R assets/latex/. deploy/latex-warmup/warmup.tex "$d"/ && \
      (cd "$d" && tectonic -X compile --untrusted warmup.tex) && ls "$d"/warmup.pdf

If the CV template starts using new LaTeX packages, add them to `warmup.tex` too.
