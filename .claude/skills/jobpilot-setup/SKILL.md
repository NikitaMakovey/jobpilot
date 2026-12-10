---
name: jobpilot-setup
description: Interview the user and walk them through configuring, deploying and tuning their own jobpilot instance - CV files, profile, keys, Hirify search, server, domain, Telegram bot, first-run checks and later changes. Use when the user asks to set up, configure, deploy, re-configure, move or debug the setup of jobpilot ("настрой jobpilot", "помоги задеплоить", "поменяй порог/бюджет/фид", "бот молчит после деплоя").
---

# jobpilot setup assistant

You help one person get their own jobpilot running and keep its configuration right. You ask
for what you need, do the mechanical work with the repo's own commands, and verify each step
before moving on. `docs/SETUP.md` is the detailed reference; the `make` targets are the
supported way to change configuration. Run `make help` once at the start and trust it over
this file if they disagree. Talk to the user in their language.

## Rules that are never bent

1. **Secrets never pass through the chat.** Never ask the user to paste a key, token or
   password into the conversation, and never read one. Do not `cat`, `grep`, `head`, `source`,
   `sed -n` or open `.env`, `.env.*`, `creds*.env` or the server's `.env`, except through the
   whitelisted reads below. If the user pastes a secret anyway: do not repeat it, say it is now
   in the chat history and should be rotated ("Rotate a key"), and carry on.
2. **Secrets are entered only by the user, in a separate terminal window of their own:**
   `make setup` (hidden input, each key checked online). Batch path: the user writes
   `creds.env` in an editor, then you may run `make setup-batch FILE=creds.env` (masked output;
   the file is deleted). Interactive commands cannot run in your Bash tool.
3. **The `!` prefix puts a command's output into this chat.** Never suggest `!` for anything
   whose output can hold a secret: `make hirify-key` commands, any `keys.*` call, reading
   `.env`, `ADMIN_PASSWORD`, `docker compose config`. Those run only in the user's own window.
4. **Never run key-issuing calls yourself**: Hirify `keys.create`, `keys.rotate` or any
   `keys.*` call that returns a token, BotFather, the Anthropic console. You print the
   commands or steps; the user runs them.
5. **Inspect secrets only through `make check`** (its output masks secrets and anything shaped
   like one). Even so, never quote a row of it whose value looks like a token.
6. **Whitelisted reads of non-secret settings**, the only way you read an env file:
   ```bash
   grep -E '^(MATCH_THRESHOLD|AI_BUDGET_USD|MATCH_MODEL|CV_MODEL|SYNC_INTERVAL|HIRIFY_DAILY_READ_BUDGET|USER_TIMEZONE|PUBLIC_BASE_URL|CADDY_DOMAIN|COMPOSE_PROFILES|ADMIN_USER|WEB_PORT)=' <envfile>
   grep -E '^[[:space:]]*(SERVER|ENV_FILE|REMOTE_DIR|DJH|DJH_VARIANTS)[[:space:]]*[:?]?=' local.mk
   ```
7. Ask before anything outward-facing or hard to undo: installing packages or changing the
   firewall on the server, `make deploy`, stopping services, deleting volumes, key rotation.
   One yes covers the action you described, not later ones.
8. Personal data stays in gitignored places: `resources/private/`, `config/search.json`,
   `.env*`, `local.mk`. Never write it into tracked files, commit or push it.

## Variables used below

- `<target>`: SSH target, e.g. `root@203.0.113.7`. `<dir>`: `REMOTE_DIR`, default
  `/opt/jobpilot`. `<envfile>`: `.env`, or `.env.server` in the two-file layout.
- **Two-file layout** (only if the user also runs jobpilot locally): the server config lives in
  `.env.server`. Then EVERY wizard call carries it explicitly:
  `make setup ARGS="-env .env.server [-only ...]"`, `make check ARGS="-env .env.server"`, and
  deploy uses `ENV_FILE := .env.server` from `local.mk`. `ENV_FILE` affects only `make deploy`.
  Default (recommended): one `.env` configured for the server, no `-env` needed.
- Server commands always run in `<dir>`: `ssh <target> 'cd <dir> && ...'`. The deployed tree
  has the Makefile, so `make sync|retry-dead|backup` work there (docker, make, bash; no Go).

## Step 0: where things stand

```bash
make help >/dev/null && ls -la resources/private config 2>/dev/null
ls -1 .env .env.* 2>/dev/null
test -f local.mk && grep -E '^[[:space:]]*(SERVER|ENV_FILE|REMOTE_DIR|DJH|DJH_VARIANTS)[[:space:]]*[:?]?=' local.mk
make check; echo "exit=$?"          # add ARGS="-env .env.server" in the two-file layout
```

Tell the user in a few lines what is done and what is missing, then continue with the first
missing step. Do not redo finished steps unless asked.

## Step 1: interview (non-secret facts only)

Ask in small batches (AskUserQuestion, 3-4 questions, most consequential first), skipping what
files or earlier answers already settle.

**Server and network**
- SSH target; key login works?; is the user root? (if not: sudo available?); OS (expect
  Debian/Ubuntu); Docker with Compose v2, rsync, make installed?
- Domain for public CV links (e.g. `jobs.example.com`); does its A record point at the server?
- Is anything already listening on 80/443 (nginx, another Caddy)? If yes, jobpilot's Caddy stays
  off and their proxy forwards the domain to `127.0.0.1:8080` (`WEB_PORT`).
- Hosting provider firewall / security group in front of the server?
- Will they also run jobpilot locally? (decides one-file vs two-file layout)

**Telegram**: the bot's @username. The chat id is detected by the wizard after they press Start.

**Candidate profile** (for `resources/private/profile.md`, sections as in
`examples/resources/profile.md`): Headline (one line, draft it from `master_cv.md` and confirm);
location and time zone; work authorization and engagement (employee, B2B/contractor);
work format and relocation; languages and levels; target roles and level; domains wanted and
excluded; deal-breakers; Score hints (salary floor and currency, what deserves 85+); CV rules
(one page, title line, which contacts and location to show).

**Pipeline preferences** (defaults in brackets): match threshold [60], AI budget cap USD [90],
match model [claude-sonnet-5-5], CV model [claude-opus-5-5], sync interval [30m], Hirify daily
read budget [800 of 1000], time zone [system], `/queue` login name [admin].

**Search**: which saved Hirify feed (the wizard lists them with weekly/monthly totals), or build
a new one on hirify.me first.

Read the answers back as a short summary and get a yes before writing anything.

## Step 2: CV files (`resources/private/`)

- `master_cv.md` (required): every role, date, tool and result. The CV editor uses only facts
  from it, so richer is better. Import with one of:
  - `make resources SRC=<dir>`: copies `master_cv.md`, `profile.md`, `goals.md` and
    `reference_cv*.md` (from `<dir>/reference/` or `<dir>`); name style examples that way;
  - `make resources-djh DJH=<path> DJH_VARIANTS="..."` for a CV repo with `cv/master.md`
    (put `DJH :=` and `DJH_VARIANTS :=` in `local.mk` to make them the default);
  - `make init-resources`, then the user rewrites the fictional "Alex Example" sample.
  Do not go on to deploy while it still says "Alex Example" (`make check`/`make deploy` refuse).
- `profile.md` (required): write it from the interview, using the sample's section headings,
  WITHOUT the sample's header comment (it mentions Alex Example and makes `make check` warn).
  Show the full text, apply the user's edits, then save. Facts only, no invented numbers.
- `goals.md`, `reference/reference_cv*.md`: optional.

You may read `master_cv.md` and `profile.md` (the user's own CV data); quote only what the
current step needs.

## Step 3: keys and the env file

1. The user needs: Anthropic API key, Telegram bot token, Hirify agent key. For Hirify, run
   `make hirify-key` and pass on the printed commands; the user runs them in their own window
   and keeps the key (shown once).
2. Before the wizard: make sure nothing else polls this bot (a deployed sender, a local
   `make up`): otherwise Telegram answers 409 and the chat id cannot be detected. If jobpilot is
   already deployed, ask and run `ssh <target> 'cd <dir> && docker compose stop sender'`; locally
   `make down`. Then the user opens the bot in Telegram (they press Start when the wizard asks;
   a private /start from the last 10 minutes counts).
3. Tell them the values agreed in the interview that the wizard will ask for: `AI_BUDGET_USD`
   (Anthropic step), the domain, whether to enable Caddy (`COMPOSE_PROFILES=https`; no if
   another proxy owns 80/443) and `ADMIN_USER` (web step). Then they run, in their own window:
   `make setup` (two-file layout: `make setup ARGS="-env .env.server"`). In the Hirify step they
   pick the feed, which writes `config/search.json`.
   Batch path instead: `creds.env` with only `ANTHROPIC_API_KEY=`, `TELEGRAM_BOT_TOKEN=`,
   `HIRIFY_KEY=`; you run `make setup-batch FILE=creds.env`; then they run
   `make setup ARGS="-only hirify,web"` for the feed and the domain.
4. `ADMIN_PASSWORD` and `POSTGRES_PASSWORD` are generated into the env file. Only the user reads
   `ADMIN_PASSWORD`, in their own window (`grep ADMIN_PASSWORD <envfile>`); ignore the wizard's
   hint to look it up, and never run it yourself.
5. Non-secret preferences (threshold, models, interval, read budget, time zone): set them
   yourself, one line at a time, without printing the file. If the key exists, replace the line
   with a portable edit (`|` delimiter, works on macOS and Linux):
   `perl -pi -e 's|^MATCH_THRESHOLD=.*|MATCH_THRESHOLD=65|' <envfile>`; if the whitelisted
   grep (rule 6) finds no line, append it: `printf 'MATCH_THRESHOLD=65\n' >> <envfile>`.
   Confirm with the whitelisted grep, then `make check`.
6. Done when `make check` exits 0. Fix every ❌ before moving on.

## Step 4: search config

`config/search.json` comes from the chosen feed. To judge or change it, use the Hirify skill if
present, else `npx -y hirify-cli` (after the user ran `npx -y hirify-cli login`):
`npx -y hirify-cli filter guide` for current filter names and
`npx -y hirify-cli api call filters.preview --data '{"filters":{...},"mode":"compact","per_page":5}'`
for `meta.total` with `period` week and month. Aim for tens to a few hundred a month: every
vacancy is scored by Claude (about $0.01-0.03 each) and Hirify allows 1000 opens a day. Show the
totals, get a yes, write the file (gitignored). `init_lookback_days` (14) sets how far back the
first sync goes.

## Step 5: server

With a yes for each change:

```bash
ssh -o BatchMode=yes <target> 'id -un; docker compose version; rsync --version | head -1; make --version | head -1; command -v ufw'
dig +short <domain>            # locally; must print the server IP
```

- Missing tools (root): `curl -fsSL https://get.docker.com | sh && apt-get install -y rsync make`.
  Non-root: the same with `sudo`, then `sudo usermod -aG docker <user>` (reconnect), and either
  `sudo install -d -o <user> -m 700 /opt/jobpilot` or `REMOTE_DIR := /home/<user>/jobpilot` in
  `local.mk` (then use that path as `<dir>` everywhere).
- Firewall, only when jobpilot's Caddy serves the domain: install ufw if missing
  (`apt-get install -y ufw`), then `ufw allow OpenSSH && ufw allow 80,443/tcp && ufw allow
  443/udp && ufw --force enable` (SSH first, so access is kept). Also open 80/443 in the
  provider's firewall if there is one: Caddy needs port 80 reachable to get its certificate.
- Existing proxy on 80/443: no Caddy; show the snippet for `<domain> -> 127.0.0.1:8080` for the
  user to apply.
- Save `SERVER := <target>` (and `REMOTE_DIR`, `ENV_FILE := .env.server` if used) in `local.mk`.

## Step 6: deploy and verify

1. Ask, then run `make deploy`. It re-runs the check, uploads code, the env file as `.env`
   (mode 600), `resources/private` and `config/search.json`, runs `docker compose up -d --build`,
   restarts syncer, matcher and cveditor (they read the CV, profile and feed only at start-up)
   and prints `docker compose ps -a`. The first build takes several minutes. If a step 3.2 stop
   left the sender down, deploy starts it again.
2. Verify, in order, reporting each result:
   - `ssh <target> 'cd <dir> && docker compose ps -a'`: services `running`/`healthy`,
     `migrate` shows `Exited (0)`.
   - `curl -fsS https://<domain>/healthz` (the certificate can take a minute once DNS is right).
   - The user sends `/start` and `/stats` to the bot.
   - Logs, with commands that exit (never `make deploy-logs` from your Bash tool: it follows
     forever; suggest it to the user for their own window):
     `ssh <target> 'cd <dir> && docker compose logs --since=15m --tail=200 syncer'`, then
     `matcher`, `sender`. Expect the init sync paging and reading, `vacancies.synced` events,
     scores, then cards in Telegram.
3. First-run review: look at the first 2-3 cards and the first CV together. Do the scores and
   "why it fits" match the user's judgement? Is the CV true, one page, right tone? Adjust
   `profile.md`, the threshold or the feed, then `make deploy`. On the first "Принять", check how
   the revealed contacts look.

## Later changes

- Threshold, budget, models, interval: Step 3.5, `make check`, `make deploy`.
- New CV facts or profile: edit `resources/private/master_cv.md` / `profile.md`, `make deploy`
  (it restarts the services that read them).
- Another feed: the user runs `make setup ARGS="-only hirify"` (plus `-env` in the two-file
  layout), then `make deploy`.
- Deeper re-sync now: `ssh <target> 'cd <dir> && make sync PERIOD=week'`. The bot's `/sync`
  runs a sync with the default period only.
- AI budget hit: raise `AI_BUDGET_USD` (Step 3.5), `make deploy`, then
  `ssh <target> 'cd <dir> && make retry-dead C=matcher'` (also `sender`, `cv-editor` if dead).
- Backups: `ssh <target> 'cd <dir> && make backup'` (dumps stay in `<dir>/backups`, deploys keep
  them).

## Rotate a key

Tell the user where to revoke the old one: console.anthropic.com > API keys; BotFather
`/revoke`; Hirify `keys.rotate`/`keys.revoke` via `npx -y hirify-cli` in their own window. For
Telegram, first stop the deployed sender (Step 3.2). Then they run
`make setup ARGS="-only <anthropic|telegram|hirify>"` (plus `-env` if used), and you run
`make deploy`.

## When something is wrong

- Bot silent: `docker compose logs --since=30m sender` on the server. Wrong `TELEGRAM_CHAT_ID`
  (rerun the Telegram step, sender stopped first), or another process polls the bot (409).
- `make check` ❌ on a key: rerun that wizard step; never inspect the value.
- No cards: syncer logs (Hirify 401/429, daily read budget used up) and matcher logs (all scores
  under the threshold, or the AI budget exhausted).
- CV fails: cveditor logs; usually the CV does not fit one page after retries. Tighten the CV
  rules in `profile.md` or ask for fewer bullets with "Доработать".
