# jobpilot — common tasks. `make help` lists targets.
SHELL := /bin/bash
.DEFAULT_GOAL := help

# Personal overrides (gitignored), e.g. `SERVER := root@1.2.3.4` or `DJH := ../my-cv-repo`.
-include local.mk

GO        ?= go
PKG       ?= ./...
COMPOSE   ?= docker compose
RES       := resources/private
SERVER    ?=
REMOTE_DIR ?= /opt/jobpilot
ENV_FILE  ?= .env
PERIOD    ?=
ARGS      ?=
GO_IMAGE  ?= golang:1.26
# SERVER: ssh target for deploy, e.g. root@1.2.3.4. ENV_FILE: env file uploaded by `make deploy` as .env
# (e.g. .env.server). PERIOD: for `make sync`, day|three_days|week|month. ARGS: extra setup flags.

# The setup wizard runs with the local Go toolchain, or inside $(GO_IMAGE) when Go is not installed
# (only Docker needed). The container runs as the current user so .env stays owned by you; the Go
# caches live in ./.cache (gitignored). TZ is passed so the wizard proposes your local time zone.
HOST_TZ   := $(shell readlink /etc/localtime 2>/dev/null | sed -n 's|.*zoneinfo/||p')
ifeq ($(shell command -v $(GO) 2>/dev/null),)
SETUP_RUN = docker run --rm $(1) -v "$(CURDIR):/src" -w /src --user "$$(id -u):$$(id -g)" \
	  -e HOME=/tmp -e GOCACHE=/src/.cache/go-build -e GOMODCACHE=/src/.cache/go-mod -e GOTOOLCHAIN=local \
	  -e TZ="$(HOST_TZ)" $(GO_IMAGE) go run ./cmd/setup
else
SETUP_RUN = $(GO) run ./cmd/setup
endif

.PHONY: help
help: ## show this help
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}'

##@ Go
.PHONY: build
build: ## build all binaries into ./bin
	@mkdir -p bin
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/ ./cmd/...

.PHONY: test
test: ## run tests against a throwaway postgres container (needs docker)
	@set -euo pipefail; \
	name="jobpilot-test-pg-$$$$"; \
	docker run -d --rm --name "$$name" -e POSTGRES_PASSWORD=test -e POSTGRES_DB=jobpilot \
	  -p 127.0.0.1::5432 postgres:16-alpine >/dev/null; \
	trap 'docker rm -f "$$name" >/dev/null 2>&1 || true' EXIT; \
	for i in $$(seq 1 60); do \
	  docker exec "$$name" pg_isready -h 127.0.0.1 -U postgres -d jobpilot >/dev/null 2>&1 && break; sleep 0.5; \
	done; \
	port="$$(docker port "$$name" 5432/tcp | head -1 | sed 's/.*://')"; \
	echo "postgres on 127.0.0.1:$$port"; \
	TEST_DATABASE_URL="postgres://postgres:test@127.0.0.1:$$port/jobpilot?sslmode=disable" \
	  $(GO) test -race -count=1 $(PKG)

.PHONY: test-unit
test-unit: ## run tests without postgres (integration tests are skipped)
	$(GO) test -race -count=1 $(PKG)

.PHONY: lint
lint: ## go vet + gofmt check
	$(GO) vet $(PKG)
	@out="$$(gofmt -l $$(git ls-files '*.go' 2>/dev/null || find . -name '*.go' -not -path './vendor/*'))"; \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

##@ Docker compose (local or on the server)
.PHONY: env
env: ## create .env from .env.example if missing (better: `make setup`)
	@test -f .env && echo ".env уже есть" || { cp .env.example .env; chmod 600 .env; echo "создан .env — заполните его: make setup"; }

.PHONY: up
up: ## build image and start all services (COMPOSE_PROFILES=https adds Caddy)
	$(COMPOSE) up -d --build --remove-orphans
	$(COMPOSE) ps

.PHONY: down
down: ## stop all services (data volumes are kept)
	$(COMPOSE) down

.PHONY: logs
logs: ## follow logs (S=sender to filter one service)
	$(COMPOSE) logs -f --tail=200 $(S)

.PHONY: ps
ps: ## service status
	$(COMPOSE) ps

.PHONY: migrate
migrate: ## apply database migrations
	$(COMPOSE) run --rm migrate

.PHONY: psql
psql: ## open psql in the postgres container
	$(COMPOSE) exec postgres sh -c 'psql -U "$$POSTGRES_USER" -d "$$POSTGRES_DB"'

.PHONY: sync
sync: ## ask the running syncer for a manual sync now (PERIOD=week|month for a deeper re-sync)
	@p="$(strip $(PERIOD))"; case "$$p" in ""|day|three_days|week|month) ;; *) echo "неверный PERIOD=$$p (day|three_days|week|month)"; exit 1;; esac; \
	if [ -n "$$p" ]; then v="{\"period\":\"$$p\"}"; else v='{}'; fi; \
	$(COMPOSE) exec -T postgres sh -c 'psql -v ON_ERROR_STOP=1 -U "$$POSTGRES_USER" -d "$$POSTGRES_DB"' <<< \
	  "INSERT INTO kv (key, value, updated_at) VALUES ('sync_requested', '$$v', now()) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now();"; \
	echo "синхронизация запрошена ($${p:-период по умолчанию}); syncer подхватит её в течение ~30 с"

.PHONY: retry-dead
retry-dead: ## requeue dead event deliveries for consumer C (matcher|sender|cv-editor)
	@test -n "$(C)" || { echo "использование: make retry-dead C=matcher"; exit 1; }
	$(COMPOSE) exec -T postgres sh -c 'psql -v ON_ERROR_STOP=1 -U "$$POSTGRES_USER" -d "$$POSTGRES_DB"' <<< \
	  "UPDATE deliveries SET status='pending', attempts=0, run_after=now(), locked_until=NULL, updated_at=now() WHERE consumer='$(C)' AND status='dead'; SELECT pg_notify('events_$(C)', '');"

.PHONY: backup
backup: ## dump the database to ./backups/jobpilot-<ts>.sql.gz
	@mkdir -p backups
	$(COMPOSE) exec -T postgres sh -c 'pg_dump -U "$$POSTGRES_USER" -d "$$POSTGRES_DB"' | gzip > backups/jobpilot-$$(date -u +%Y%m%dT%H%M%SZ).sql.gz
	@ls -lh backups | tail -1

.PHONY: cv-sample
cv-sample: ## render the built-in fictional sample CV inside the image (offline) -> data/sample_cv.pdf
	@mkdir -p data
	docker run --rm --network none -v "$(CURDIR)/data:/out" \
	  jobpilot:latest cveditor -render-sample /out/sample_cv.pdf

.PHONY: warmup-image
warmup-image: ## build only the tectonic stage (checks the LaTeX toolchain + package cache)
	docker build --target warmup -t jobpilot-warmup .

##@ Setup: credentials and personal files (see docs/SETUP.md)
.PHONY: setup
setup: ## interactive wizard: keys one by one, each checked online and saved to .env (ARGS="-only telegram")
	@$(call SETUP_RUN,-it) $(ARGS)

# The key file must live inside the repo (the Docker fallback mounts only the repo) and must be
# git-ignored, so that `git add .`, `make deploy` and the image build never pick it up. It is
# deleted after the import (the keys are in .env by then); KEEP=1 keeps it.
.PHONY: setup-batch
setup-batch: ## import all keys at once: FILE=creds.env (deleted afterwards; KEEP=1 keeps it), or paste into stdin without FILE
	@f="$(strip $(FILE))"; \
	if [ -n "$$f" ]; then \
	  test -f "$$f" || { echo "файл не найден: $$f"; exit 1; }; \
	  case "$$(basename "$$f")" in *creds*.env) ;; *) echo "❌ назовите файл creds.env (имена *creds*.env в .gitignore и .dockerignore; после импорта файл удаляется)"; exit 1;; esac; \
	  if git rev-parse --is-inside-work-tree >/dev/null 2>&1 && ! git check-ignore -q "$$f"; then \
	    echo "❌ $$f не в .gitignore — ключи могут попасть в git. Положите его в корень репозитория."; exit 1; \
	  fi; \
	  rm_flag="-rm"; [ -n "$(KEEP)" ] && rm_flag=""; \
	  $(call SETUP_RUN,-i) -from "$$f" $$rm_flag $(ARGS); \
	else \
	  echo "Запускаю мастер (первый запуск без Go может минуту скачивать образ)…"; \
	  $(call SETUP_RUN,-i) -from - $(ARGS); \
	fi

.PHONY: check
check: ## readiness check of .env, keys (online), resources/private and config/search.json; exit 1 if not ready
	@$(call SETUP_RUN,-i) -check $(ARGS)

.PHONY: init-resources
init-resources: ## new user: copy the fictional samples from examples/resources into resources/private (never overwrites)
	@set -euo pipefail; mkdir -p $(RES)/reference; \
	for f in master_cv.md profile.md goals.md; do \
	  if [ -e "$(RES)/$$f" ]; then echo "  оставлен $(RES)/$$f (уже есть)"; \
	  else cp "examples/resources/$$f" "$(RES)/$$f"; echo "  создан   $(RES)/$$f"; fi; \
	done; \
	echo; echo "Теперь перепишите $(RES)/master_cv.md и $(RES)/profile.md своими данными (docs/SETUP.md, шаг 1)."; \
	echo "Пока там образец «Alex Example», make check показывает ❌."

.PHONY: resources
resources: ## copy your files from SRC=<dir> (master_cv.md, profile.md, goals.md, reference/reference_cv*.md) into resources/private
	@set -euo pipefail; src="$(strip $(SRC))"; \
	test -n "$$src" || { echo "использование: make resources SRC=путь/к/папке   (или 'make init-resources', чтобы начать с образцов)"; exit 1; }; \
	test -f "$$src/master_cv.md" || { echo "$$src/master_cv.md не найден (он обязателен)"; exit 1; }; \
	mkdir -p $(RES)/reference; \
	for f in master_cv.md profile.md goals.md; do \
	  if [ -f "$$src/$$f" ]; then cp "$$src/$$f" "$(RES)/$$f"; echo "  скопирован $(RES)/$$f"; fi; \
	done; \
	for f in "$$src"/reference/reference_cv*.md "$$src"/reference_cv*.md; do \
	  [ -f "$$f" ] || continue; cp "$$f" "$(RES)/reference/"; echo "  скопирован $(RES)/reference/$$(basename "$$f")"; \
	done; \
	test -f $(RES)/profile.md || echo "  внимание: нет profile.md — запустите 'make init-resources' и заполните его"; \
	chmod -R u+rwX,go+rX $(RES)

# Optional: import from a CV repository with the layout cv/master.md, profile/goals.md and
# cv/variants/<variant>/*.md. Set DJH (path) and DJH_VARIANTS (variant folder names) in the
# gitignored local.mk or on the command line; nothing is assumed by default.
DJH          ?=
DJH_VARIANTS ?=
.PHONY: resources-djh
resources-djh: ## import from a CV repo with cv/master.md layout: DJH=<path> DJH_VARIANTS="v1 v2" (writes profile.md only if absent)
	@set -euo pipefail; src="$(strip $(DJH))"; \
	test -n "$$src" && test -d "$$src" || { echo "задайте DJH=путь/к/репозиторию-резюме (или 'DJH := ...' в local.mk)"; exit 1; }; \
	test -f "$$src/cv/master.md" || { echo "$$src/cv/master.md не найден — цель только для репозитория с такой структурой; иначе: make resources SRC=..."; exit 1; }; \
	mkdir -p $(RES)/reference; \
	cp "$$src/cv/master.md" $(RES)/master_cv.md; echo "  скопирован $(RES)/master_cv.md"; \
	if [ -f "$$src/profile/goals.md" ]; then cp "$$src/profile/goals.md" $(RES)/goals.md; echo "  скопирован $(RES)/goals.md"; fi; \
	[ -n "$(strip $(DJH_VARIANTS))" ] || echo "  DJH_VARIANTS не задан — эталонные резюме не копирую"; \
	for v in $(DJH_VARIANTS); do \
	  md="$$(ls "$$src/cv/variants/$$v"/*.md 2>/dev/null | grep -v -e '/ats-check.md$$' -e '/README.md$$' | head -1 || true)"; \
	  [ -n "$$md" ] || { echo "  пропуск варианта $$v (нет .md)"; continue; }; \
	  name="reference_cv_$$(echo "$$v" | sed -E 's/^[0-9]+-//; s/-/_/g').md"; \
	  cp "$$md" "$(RES)/reference/$$name"; echo "  скопирован $(RES)/reference/$$name"; \
	done; \
	if [ -e $(RES)/profile.md ]; then echo "  оставлен $(RES)/profile.md (уже есть)"; \
	else cp examples/resources/profile.md $(RES)/profile.md; echo "  создан $(RES)/profile.md из образца — ЗАПОЛНИТЕ ЕГО"; fi; \
	chmod -R u+rwX,go+rX $(RES)

.PHONY: hirify-key
hirify-key: ## print the commands to issue a Hirify agent API key (does not run them)
	@echo "1) Войдите один раз (откроется браузер; на сервере без браузера добавьте --no-browser):"
	@echo "     npx -y hirify-cli login"
	@echo "2) Выпустите агентский ключ (он показывается ОДИН раз — вставьте его в 'make setup'):"
	@echo "     npx -y hirify-cli api call keys.create --data '{\"label\":\"jobpilot\"}' --json"
	@echo "   (схема: npx -y hirify-cli capabilities show keys.create --json — только 'label', до 60 символов)"
	@echo "3) Лимиты по ключу: make check (или HIRIFY_KEY=... npx -y hirify-cli account show)"

##@ Server
# Code goes over rsync and the image is built on the server. Personal files (.env, resources/private,
# config/search.json) are uploaded separately with tight permissions and are mounted at runtime;
# .dockerignore keeps them out of every image. REMOTE_DIR is chmod 700, so on the server only the
# ssh user can read them; inside the containers the read-only mounts are readable by the app user.
SSH_TARGET = $(strip $(SERVER))
.PHONY: deploy
deploy: ## upload code + ENV_FILE (as .env, 600) + resources/private + config/search.json to SERVER, then compose up
	@test -n "$(SSH_TARGET)" || { echo "использование: make deploy SERVER=user@host [ENV_FILE=.env.server] [REMOTE_DIR=$(REMOTE_DIR)] [SKIP_CHECK=1]"; exit 1; }
	@test -f "$(strip $(ENV_FILE))" || { echo "$(ENV_FILE) не найден: сначала make setup"; exit 1; }
	@test -s $(RES)/master_cv.md || { echo "нет $(RES)/master_cv.md: make init-resources и впишите своё резюме"; exit 1; }
	@! grep -q 'Alex Example' $(RES)/master_cv.md || { echo "$(RES)/master_cv.md — всё ещё образец «Alex Example»: впишите своё резюме (docs/SETUP.md, шаг 1)"; exit 1; }
	@test -s config/search.json || { echo "нет config/search.json: make setup ARGS=\"-only hirify\""; exit 1; }
	@if grep -Eq '^PUBLIC_BASE_URL=https?://(localhost|127\.0\.0\.1)' "$(strip $(ENV_FILE))"; then \
	  echo "внимание: PUBLIC_BASE_URL в $(ENV_FILE) указывает на localhost — ссылки из Telegram не откроются."; \
	  echo "          исправить: make setup ARGS=\"-only web\" (или отдельный файл: ENV_FILE=.env.server)"; fi
	@if [ -z "$(SKIP_CHECK)" ]; then $(call SETUP_RUN,-i) -check -env "$(strip $(ENV_FILE))" || { echo "исправьте пункты с ❌ выше или запустите с SKIP_CHECK=1"; exit 1; }; fi
	ssh $(SSH_TARGET) 'mkdir -p $(REMOTE_DIR)/resources/private $(REMOTE_DIR)/config && chmod 700 $(REMOTE_DIR)'
	rsync -az --delete \
	  --exclude '/.git/' --exclude '/.env' --exclude '/.env.*' --exclude '/data/' --exclude '/bin/' \
	  --exclude '/backups/' --exclude '/.cache/' --exclude '/resources/private/' --exclude '/config/search.json' \
	  --exclude '/local.mk' --exclude '*creds*.env' --exclude '*.test' --exclude '.DS_Store' \
	  ./ $(SSH_TARGET):$(REMOTE_DIR)/
	@# rsync -a keeps the local modes (.env is 600 from the start); final modes are set over ssh
	@# because macOS ships openrsync without --chmod.
	@# syncer/matcher/cveditor read search.json, master_cv.md and profile.md only at start-up, and the
	@# bind-mounted files changing does not recreate containers, so they are restarted on every deploy.
	chmod 600 "$(strip $(ENV_FILE))"
	rsync -az --delete $(RES)/ $(SSH_TARGET):$(REMOTE_DIR)/$(RES)/
	rsync -az config/search.json $(SSH_TARGET):$(REMOTE_DIR)/config/search.json
	rsync -az "$(strip $(ENV_FILE))" $(SSH_TARGET):$(REMOTE_DIR)/.env
	ssh $(SSH_TARGET) 'set -e; chmod 700 $(REMOTE_DIR); cd $(REMOTE_DIR); chmod 600 .env; \
	  chmod -R u=rwX,go=rX $(RES) config; \
	  docker compose up -d --build --remove-orphans; \
	  docker compose restart syncer matcher cveditor; \
	  docker compose ps -a'

.PHONY: deploy-logs
deploy-logs: ## follow logs on the server (S=service)
	@test -n "$(SSH_TARGET)" || { echo "использование: make deploy-logs SERVER=user@host"; exit 1; }
	ssh -t $(SSH_TARGET) 'cd $(REMOTE_DIR) && docker compose logs -f --tail=200 $(S)'
