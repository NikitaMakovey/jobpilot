# Contributing to jobpilot

Thanks for your interest! jobpilot is a small personal-use tool. Bug fixes, docs improvements
(an English translation of [`docs/SETUP.md`](docs/SETUP.md) and of the Telegram bot texts is very welcome)
and focused features are all appreciated.

## Before you start

- For anything bigger than a small fix, open an issue first so we can agree on the approach.
- **Never commit or paste real keys or personal data**: `.env`, `resources/private/`, `config/search.json`,
  `local.mk` and `*creds*.env` are gitignored for a reason. Test data must be fictional
  (see `examples/` and `internal/*/testdata`).
- Security problems go through [SECURITY.md](SECURITY.md), not public issues.

## Development setup

Requirements: Go 1.26+ (see `go.mod`), Docker, `make`.

```bash
git clone https://github.com/NikitaMakovey/jobpilot.git
cd jobpilot
make build       # builds ./bin/*
make lint        # go vet + gofmt check
make test        # all tests; starts a throwaway postgres:16-alpine container (needs Docker)
make test-unit   # no Docker: database-backed tests are skipped
```

- **Postgres**: integration tests read `TEST_DATABASE_URL` and skip without it. `make test` starts a
  temporary container and sets it for you. To use your own database:
  `TEST_DATABASE_URL=postgres://postgres:test@127.0.0.1:5432/jobpilot?sslmode=disable go test -race -p 1 ./...`
  (each test gets its own schema; CI adds `-p 1` to run packages one at a time against the shared database).
- **Tectonic (optional)**: LaTeX compile tests run only when `tectonic` is on `PATH` or `TECTONIC_BIN`
  points to it; otherwise they skip (the end-to-end test falls back to a fake renderer). Install it from
  <https://tectonic-typesetting.github.io/>. CI runs without it; the Docker build compiles a real CV.
- **Golden file**: after an intended change to the LaTeX output, refresh it with
  `go test ./internal/cvrender -update` and review the diff.
- **Docker image**: `docker build -t jobpilot:dev .` (also warms the LaTeX cache, so it needs network).

## Code style

- `gofmt` and `go vet ./...` must be clean (`make lint`); CI enforces both.
- Keep the existing layout: binaries in `cmd/<service>`, code in `internal/<package>`, configuration only
  through environment variables (`internal/config`, documented in `.env.example`).
- Add or update tests for behaviour changes. Tests must not call real Hirify, Anthropic or Telegram APIs.
- User-facing behaviour changes should update `README.md` and/or `docs/`.

## Pull requests

1. Fork the repo and create a branch from `master`.
2. Make your change with tests; run `make lint` and `make test`.
3. Open a PR and fill in the template. Keep PRs focused; describe what changed and how you tested it.
4. CI (gofmt, vet, build, tests with Postgres, Docker build) must pass before merge.

## Releases (maintainers)

- Release tags must be semver: `v1.2.3` (optionally `v1.2.3-rc.1`). Pushing such a tag runs
  `.github/workflows/release.yml`, which builds `linux/amd64` + `linux/arm64` and pushes
  `ghcr.io/nikitamakovey/jobpilot`. Other tags do not trigger it.
- After the **first** release, open the package settings on GitHub (Packages → jobpilot →
  Package settings) and set its visibility to **Public**: GHCR creates new packages as private, so
  `docker pull` fails for everyone else until then. The documented setup (`make up`, `make deploy`)
  builds the image locally and does not need the published image.
- Keep **Private vulnerability reporting** enabled (Settings → Code security), since
  [SECURITY.md](SECURITY.md) relies on it.

By contributing you agree that your contribution is licensed under the [MIT License](LICENSE).
