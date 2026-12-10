# Third-party notices

jobpilot's own code is licensed under the MIT License (see [`LICENSE`](LICENSE)). The repository and
the Docker image also contain or download the third-party components below. They keep their own
licenses. The MIT License of this project does not apply to them.

## Files included in this repository

| Path | Component | Author / source | License |
|---|---|---|---|
| `assets/latex/jobpilot-cv.cls` | Modified copy of `awesome-cv.cls` from Awesome CV, upstream commit [`b7b6340`](https://github.com/posquit0/Awesome-CV/blob/b7b6340/awesome-cv.cls) (2019-02-27) | Claud D. Park ([posquit0/Awesome-CV](https://github.com/posquit0/Awesome-CV)); modifications by the jobpilot contributors | [LaTeX Project Public License v1.3c](https://www.latex-project.org/lppl/lppl-1-3c/) |
| `assets/latex/fonts/Roboto-*.ttf` | Roboto fonts | Google Inc. ([googlefonts/roboto](https://github.com/googlefonts/roboto)) | Apache License 2.0, full text in [`assets/latex/fonts/LICENSE`](assets/latex/fonts/LICENSE) |

`jobpilot-cv.cls` is a **modified** version of `awesome-cv.cls`, distributed under LPPL v1.3c. As the
LPPL asks for modified files, it was renamed (file and `\ProvidesClass{jobpilot-cv}`), and a notice at the
top of the file lists the changes:

1. the file and class were renamed from `awesome-cv` to `jobpilot-cv`;
2. the line `\newfontfamily\FA[Path=\@fontdir]{FontAwesome}` is commented out (the FontAwesome font file
   is not shipped);
3. the LinkedIn entry in `\makecvheader` shows `linkedin.com/in/<handle>` instead of only `<handle>`.

The original header, with the author and license notice, is kept below that notice. The unmodified
original is available upstream at the commit linked above.

No other third-party source files are vendored. Everything else tracked in git is original to this project.

## Downloaded when the Docker image is built

| Component | Source | License |
|---|---|---|
| [Tectonic](https://tectonic-typesetting.github.io/) 0.15.0 (static musl binary, sha256-pinned in `Dockerfile`) | GitHub releases of tectonic-typesetting/tectonic | MIT |
| TeX packages fetched by Tectonic into its cache during the warm-up stage | Tectonic's default TeX Live-based bundle | Each package has its own license (mostly LPPL and other free licenses) |
| Debian base image packages (`debian:bookworm-slim`, `fontconfig`, `ca-certificates`, `tzdata`) | Debian | Various free licenses, see `/usr/share/doc/*/copyright` in the image |
| Go toolchain (build stage only, not in the runtime image) | `golang:1.26` image | BSD-3-Clause |

## Go modules

Go modules are not vendored. `go build` downloads them, using the versions pinned in `go.mod` and `go.sum`,
and links them into the binaries.

Direct dependencies:

| Module | Version | License |
|---|---|---|
| `github.com/anthropics/anthropic-sdk-go` | v1.84.0 | MIT |
| `github.com/go-telegram/bot` | v1.31.1 | MIT |
| `github.com/jackc/pgx/v5` | v5.13.0 | MIT |
| `github.com/ledongthuc/pdf` | v0.0.0-20261209143936-5d80f2d4399e | BSD-3-Clause |
| `golang.org/x/time` | v0.16.0 | BSD-3-Clause |
| `golang.org/x/term` | v0.49.0 | BSD-3-Clause |

Indirect dependencies linked into the binaries:

| Module | License |
|---|---|
| `github.com/bahlo/generic-list-go` | BSD-3-Clause |
| `github.com/buger/jsonparser` | MIT |
| `github.com/go-logr/logr`, `github.com/go-logr/stdr` | Apache-2.0 |
| `github.com/invopop/jsonschema` | MIT |
| `github.com/jackc/pgpassfile`, `github.com/jackc/pgservicefile`, `github.com/jackc/puddle/v2` | MIT |
| `github.com/pb33f/ordered-map/v2` | Apache-2.0 |
| `github.com/standard-webhooks/standard-webhooks/libraries` | MIT |
| `github.com/tidwall/gjson`, `match`, `pretty`, `sjson` | MIT |
| `go.opentelemetry.io/auto/sdk`, `go.opentelemetry.io/otel` (+ `metric`, `trace`) | Apache-2.0 |
| `go.yaml.in/yaml/v4` | MIT and Apache-2.0 |
| `golang.org/x/sync`, `golang.org/x/sys`, `golang.org/x/text` | BSD-3-Clause |

The licenses were checked against each module's `LICENSE`/`COPYING` file in the Go module cache.
After changing dependencies, regenerate the list with:

```bash
go list -deps -f '{{with .Module}}{{.Path}}@{{.Version}}{{end}}' ./cmd/... | sort -u
```

## External services

jobpilot calls the Hirify, Anthropic and Telegram APIs with keys that each user provides. It does
not include code or content from those services. Your use of them is governed by their own terms.
