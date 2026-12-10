# syntax=docker/dockerfile:1.7
# One image for every jobpilot service; docker-compose picks the binary via `command`.
#
# Stages:
#   tex-base  debian + fontconfig + tectonic (static musl release, sha256-pinned)
#   warmup    compiles deploy/latex-warmup/warmup.tex with assets/latex to fill the tectonic package cache
#   build     go build ./cmd/... (CGO_ENABLED=0) -> /app/bin
#   runtime   tex-base + warmed cache + binaries + migrations/prompts/assets/examples
#
# Personal data never enters the image (.dockerignore): .env, resources/private and
# config/search.json are provided at runtime (env_file and read-only bind mounts in docker-compose.yml).
#
# Check the LaTeX toolchain alone:  docker build --target warmup -t jobpilot-warmup .

ARG GO_VERSION=1.26
ARG DEBIAN_VERSION=bookworm

############################ tex-base ############################
FROM debian:${DEBIAN_VERSION}-slim AS tex-base
ARG TARGETARCH
ARG TECTONIC_VERSION=0.15.0
ARG TECTONIC_SHA256_AMD64=dfb82876f2986862996e564fa507a9e576e0c1e3bee63c2c1bd677c2543e6407
ARG TECTONIC_SHA256_ARM64=1f59f9fb8eb65e8ba18658fc9016767e7d3e12488ded8b8fffa34254e51ce42c
RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates fontconfig curl tzdata; \
    rm -rf /var/lib/apt/lists/*; \
    case "${TARGETARCH:-amd64}" in \
      amd64) triple=x86_64-unknown-linux-musl;  sum="${TECTONIC_SHA256_AMD64}" ;; \
      arm64) triple=aarch64-unknown-linux-musl; sum="${TECTONIC_SHA256_ARM64}" ;; \
      *) echo "unsupported arch: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    url="https://github.com/tectonic-typesetting/tectonic/releases/download/tectonic%40${TECTONIC_VERSION}/tectonic-${TECTONIC_VERSION}-${triple}.tar.gz"; \
    curl -fsSL --retry 5 -o /tmp/tectonic.tgz "$url"; \
    echo "${sum}  /tmp/tectonic.tgz" | sha256sum -c -; \
    tar -xzf /tmp/tectonic.tgz -C /usr/local/bin tectonic; \
    rm /tmp/tectonic.tgz; \
    chmod 0755 /usr/local/bin/tectonic; \
    tectonic --version
# Tectonic keeps the package bundle in TECTONIC_CACHE_DIR but writes generated format files
# (xelatex.fmt) under the XDG cache dir ($HOME/.cache by default). Point both into
# /opt/tectonic-cache so the warm-up fills them and the non-root runtime user can write there.
ENV TECTONIC_CACHE_DIR=/opt/tectonic-cache \
    XDG_CACHE_HOME=/opt/tectonic-cache/xdg

############################ warmup ############################
FROM tex-base AS warmup
WORKDIR /warmup
# The public CV template (jobpilot-cv.cls + Roboto fonts) and a fictional warm-up document.
COPY assets/latex/ ./
COPY deploy/latex-warmup/warmup.tex ./
# Same invocation as internal/cvrender (`tectonic -X compile --untrusted`). The first run downloads
# every package the CV template needs into TECTONIC_CACHE_DIR; the second proves the cache is
# complete (--only-cached = no network). Verified: `docker run --network none` compiles offline.
RUN set -eux; \
    mkdir -p "$TECTONIC_CACHE_DIR" "$XDG_CACHE_HOME" out; \
    tectonic -X compile --untrusted --outdir out warmup.tex; \
    test -s out/warmup.pdf; \
    rm -rf out; mkdir out; \
    tectonic -X compile --untrusted --only-cached --outdir out warmup.tex; \
    test -s out/warmup.pdf; \
    rm -rf out; \
    test -n "$(find "$XDG_CACHE_HOME" -name '*.fmt' -print -quit)"; \
    du -sh "$TECTONIC_CACHE_DIR"

############################ build ############################
# Runs on the build machine and cross-compiles (CGO is off), so multi-arch releases do not
# compile Go under QEMU.
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-${DEBIAN_VERSION} AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-trimpath
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
# Only the Go sources: nothing else from the build context reaches this stage.
COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY migrations/ ./migrations/
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    mkdir -p /app/bin && GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -ldflags="-s -w" -o /app/bin/ ./cmd/... && ls -l /app/bin

############################ runtime ############################
FROM tex-base AS runtime
RUN set -eux; \
    apt-get purge -y --auto-remove curl; \
    groupadd --system --gid 10001 app; \
    useradd --system --uid 10001 --gid app --home-dir /home/app --create-home --shell /usr/sbin/nologin app; \
    mkdir -p /app/bin /app/data/storage /app/resources/private /app/config /opt/tectonic-cache; \
    chown -R app:app /app/data /opt/tectonic-cache
WORKDIR /app
COPY --from=warmup --chown=app:app /opt/tectonic-cache /opt/tectonic-cache
COPY --from=build /app/bin/ /app/bin/
COPY migrations/ /app/migrations/
COPY config/search.example.json /app/config/search.example.json
COPY prompts/ /app/prompts/
# assets/latex: CV template + fonts (LATEX_DIR). examples/: fictional reference CV used as a style
# example when resources/private/reference has none.
COPY assets/ /app/assets/
COPY examples/ /app/examples/
# License texts travel with the published image (Roboto's Apache 2.0 text is in assets/latex/fonts).
COPY LICENSE THIRD_PARTY_NOTICES.md /app/
ENV PATH=/app/bin:$PATH \
    TZ=UTC \
    STORAGE_DIR=/app/data/storage \
    RESOURCES_DIR=/app/resources/private \
    SEARCH_CONFIG=/app/config/search.json \
    LATEX_DIR=/app/assets/latex \
    TECTONIC_BIN=/usr/local/bin/tectonic \
    HTTP_ADDR=:8080
USER app
# resources/private (master_cv.md, profile.md, ...) and config/search.json are personal data:
# mounted read-only at runtime, never baked in. Volumes are declared in docker-compose.yml.
EXPOSE 8080
CMD ["web"]
