# Установка своего jobpilot — пошагово

Эта инструкция для тех, кто склонировал репозиторий и хочет запустить **свой** экземпляр:
со своим резюме, своим аккаунтом Hirify, своим Telegram-ботом и своим ключом Anthropic.
Ничего общего с чужими экземплярами нет: у каждого свои ключи, своя база и свой бот.

Итог за ~20 минут:

```bash
git clone https://github.com/NikitaMakovey/jobpilot.git && cd jobpilot
make init-resources      # 1. образцы файлов резюме → resources/private/ (перепишите их своими данными!)
                         #    заранее: ключ Hirify (make hirify-key) и сохранённая лента на hirify.me
make setup               # 2–3. ключи по одному, с проверкой; выбор ленты Hirify
make check               # всё ли готово (✅/❌)
make up                  # 4. запуск локально в Docker
make deploy SERVER=root@1.2.3.4   # 5. (по желанию) на сервер
```

Содержание: [Что нужно](#что-нужно) · [Шаг 0](#шаг-0-клонировать) · [Шаг 1. Резюме](#шаг-1-ваши-файлы-резюме) ·
[Шаг 2. Ключи](#шаг-2-ключи-credentials) · [Шаг 3. Поиск Hirify](#шаг-3-поиск-hirify) ·
[Шаг 4. Локальный запуск](#шаг-4-локальный-запуск) · [Шаг 5. Сервер](#шаг-5-сервер) ·
[Шаг 6. Ротация и утечки](#шаг-6-ротация-и-отзыв-ключей) · [Безопасность](#безопасность) · [FAQ](#faq)

---

## Что нужно

| Что | Зачем | Обязательно? |
|---|---|---|
| **Docker** (Docker Desktop на macOS/Windows, Docker Engine + compose plugin на Linux) | всё запускается в контейнерах | да |
| `make`, `git` | команды из этой инструкции | да (на macOS: `xcode-select --install`) |
| **Go 1.26+** | мастер настройки запускается через `go run` | нет: без Go `make setup` сам запустит его в контейнере `golang:1.26` |
| Node.js (`npx`) | один раз выпустить ключ Hirify | только для шага 2 (можно на любом компьютере) |
| Аккаунт [Hirify](https://hirify.me) с доступом к agent API **и сохранённый поиск (лента)** | источник вакансий; ленту мастер превращает в `config/search.json` — создайте её на hirify.me (поиск → «Сохранить») **до** `make setup` | да |
| Аккаунт [Anthropic Console](https://console.anthropic.com) с балансом | оценка вакансий и генерация резюме (Claude) | да |
| Telegram | бот присылает вакансии и PDF | да |
| Сервер с Docker (1 vCPU, 1–2 GB RAM) + домен | чтобы работало круглосуточно и ссылки на PDF открывались с телефона | нет, можно только локально |

Без Go мастер запускается так (это и делает `make setup`, если `go` не найден):

```bash
docker run --rm -it -v "$PWD:/src" -w /src --user "$(id -u):$(id -g)" \
  -e HOME=/tmp -e GOCACHE=/src/.cache/go-build -e GOMODCACHE=/src/.cache/go-mod \
  golang:1.26 go run ./cmd/setup
```

---

## Шаг 0. Клонировать

```bash
git clone https://github.com/NikitaMakovey/jobpilot.git
cd jobpilot
```

Все личные файлы, которые появятся дальше (`.env`, `resources/private/`, `config/search.json`,
`local.mk`, `*creds*.env`), уже в `.gitignore` и `.dockerignore` — в git и в Docker-образ они не попадут.

---

## Шаг 1. Ваши файлы резюме

```bash
make init-resources
```

Команда копирует вымышленные образцы (кандидат «Alex Example») из `examples/resources/` в
`resources/private/` и **никогда не перезаписывает** существующие файлы. Теперь перепишите их под себя:

| Файл | Обязателен | Что внутри | Кто читает |
|---|---|---|---|
| `resources/private/master_cv.md` | **да** | ваше полное резюме в Markdown: все места работы, даты, стек по каждой роли, достижения с цифрами, образование, контакты | оценка вакансий и генерация CV — это **единственный источник фактов** |
| `resources/private/profile.md` | очень желательно | где вы и в каком часовом поясе, право на работу, удалёнка/релокация, языки, целевые роли и грейды, домены, дилбрейкеры, правила для резюме (какие контакты показывать, как писать локацию) | оценка вакансий и генерация CV |
| `resources/private/goals.md` | нет | зарплата, тип компании, сроки | оценка вакансий |
| `resources/private/reference/reference_cv_<что-угодно>.md` | нет | до 3 ваших удачных резюме — пример **стиля** (тон, плотность, буллеты), не фактов | генерация CV |

Подсказки в образцах оформлены как `<!-- ... -->` — они не отправляются в Claude, их можно оставить или удалить.

> Пока `master_cv.md` совпадает с образцом или в нём остаётся имя «Alex Example», `make check` показывает
> ❌ (для `profile.md` — ⚠️), а `make deploy` отказывается выкладывать: иначе бот подбирал бы вакансии
> и писал резюме про вымышленного человека.

Если ваши файлы уже лежат в другой папке: `make resources SRC=~/my-cv` (копирует `master_cv.md`,
`profile.md`, `goals.md` и `reference/reference_cv*.md`, существующие перезаписывает).

**Почему master CV решает всё.** Claude не выдумывает факты: в резюме под вакансию попадёт только то, что
есть в `master_cv.md`. Чем он полнее, тем лучше результат:
- перечислите **все** технологии, которыми реально пользовались, у каждой роли — по ним считается совпадение со стеком вакансии;
- конкретика и цифры («сократил p95 с 800 до 120 мс», «команда из 5») — Claude не придумает их за вас;
- лишнее не страшно: master CV может быть длинным, на одну страницу его сократит генератор;
- в `profile.md` честно опишите дилбрейкеры (например, «только удалёнка», «без релокации») — иначе бот будет присылать то, что вам не подходит.

---

## Шаг 2. Ключи (credentials)

Все секреты живут в одном файле `.env` в корне репозитория (права `600`, в `.gitignore`).
Руками его править не нужно: мастер `make setup` спрашивает ключи, проверяет каждый по сети и сразу сохраняет.
Ключи на экране показываются только маской `****abcd` (последние 4 символа).

### Какие ключи нужны

| Переменная | Где взять | Как проверяется | Обязательно? |
|---|---|---|---|
| `ANTHROPIC_API_KEY` | [console.anthropic.com](https://console.anthropic.com) → Settings → API Keys → Create Key (`sk-ant-…`). Пополните баланс и задайте лимит расходов в Settings → Limits — вторая защита поверх `AI_BUDGET_USD` | запрос списка моделей; `make check` также проверяет, что `MATCH_MODEL` и `CV_MODEL` доступны ключу | да |
| `AI_BUDGET_USD` | сами: жёсткий потолок трат на Claude, по умолчанию 90 | число > 0 | да (есть дефолт) |
| `TELEGRAM_BOT_TOKEN` | [@BotFather](https://t.me/BotFather) → `/newbot` → имя и username, оканчивающийся на `bot` → токен `123456789:AA…`. Рекомендуется `/setjoingroups` → Disable | `getMe`: мастер покажет @username бота | да |
| `TELEGRAM_CHAT_ID` | **мастер определяет сам**: откройте своего бота и нажмите «Start», пока мастер ждёт | `getChat` + тестовое сообщение «✅ jobpilot подключён» | да |
| `HIRIFY_KEY` | `npx -y hirify-cli login` (вход через браузер; на сервере `--no-browser`), затем `npx -y hirify-cli api call keys.create --data '{"label":"jobpilot"}' --json` — ключ показывается **один раз**. Подсказка: `make hirify-key` | `GET /api/agent/me`: тариф, срок, лимиты | да |
| `PUBLIC_BASE_URL`, `CADDY_DOMAIN`, `COMPOSE_PROFILES` | мастер спрашивает домен: пусто/`local` → `http://localhost:8080`; домен → `https://домен` + Caddy | формат URL, совпадение с `CADDY_DOMAIN` | да (есть дефолт) |
| `ADMIN_USER`, `ADMIN_PASSWORD` | логин на страницу `/queue`; пароль **генерируется** | длина ≥ 12 | да (генерируется) |
| `POSTGRES_PASSWORD`, `DATABASE_URL` | **генерируются** автоматически | только буквы/цифры | да (генерируется) |
| `USER_TIMEZONE` | ваш часовой пояс IANA (`Europe/Berlin`, `Asia/Almaty`); мастер предложит пояс компьютера | известная зона | нет (UTC) |

Остальные настройки (`MATCH_THRESHOLD`, модели, лимиты Hirify) имеют разумные значения по умолчанию,
полный список — в [`.env.example`](../.env.example).

### Способ А: по одному (рекомендуется)

```bash
make setup
```

Перед запуском подготовьте: ключ Hirify (`make hirify-key` покажет команды) и **сохранённую ленту на hirify.me** —
шаг Hirify сразу предлагает выбрать её (подробнее — [шаг 3](#шаг-3-поиск-hirify)).

5 шагов: Anthropic → Telegram (+ chat id) → Hirify (+ выбор ленты) → веб и пароли → часовой пояс.
- ввод ключей скрыт; **Enter** — оставить текущее значение (оно перепроверяется), **`-`** — пропустить шаг;
- каждый шаг сохраняется сразу — можно прервать `Ctrl+C` и продолжить позже;
- только часть шагов: `make setup ARGS="-only telegram,hirify"` (шаги: `anthropic, telegram, hirify, web, timezone`);
- без проверки по сети: `make setup ARGS="-no-verify"` — ключи сохраняются без проверки, а **выбор ленты
  пропускается** (для него нужна сеть): `config/search.json` создайте вручную (шаг 3) или позже запустите
  `make setup ARGS="-only hirify"`.

### Способ Б: пачкой

Удобно, если ключи уже собраны (например, в менеджере паролей).

1. **Откройте своего бота в Telegram и нажмите «Start»** (или отправьте `/start`) — не раньше чем за
   10 минут до импорта. По этому сообщению найдётся `TELEGRAM_CHAT_ID`. Учитывается только личный чат;
   если `/start` прислали несколько человек, мастер ничего не выбирает сам и просит запустить шаг Telegram.
2. Создайте в **корне репозитория** файл `creds.env` (подойдёт любое имя вида `*creds*.env` — такие файлы
   в `.gitignore` и `.dockerignore`; с другим именем команда откажется работать):

   ```dotenv
   ANTHROPIC_API_KEY=sk-ant-...
   TELEGRAM_BOT_TOKEN=123456789:AA...
   HIRIFY_KEY=...
   # необязательно:
   # TELEGRAM_CHAT_ID=123456789     # если не указан — найдётся по /start из пункта 1
   # AI_BUDGET_USD=50
   # USER_TIMEZONE=Europe/Berlin
   # PUBLIC_BASE_URL=https://jobs.example.com   # пусто = http://localhost:8080
   ```

3. Импортируйте:

   ```bash
   make setup-batch FILE=creds.env    # после импорта файл удаляется сам (оставить: KEEP=1)
   ```

4. Выберите ленту Hirify (в пакетном режиме её не выбрать):

   ```bash
   make setup ARGS="-only hirify"     # Enter на вопросе о ключе — оставить импортированный
   ```

Или без файла — вставкой в терминал (ничего не остаётся на диске):

```bash
make setup-batch                   # вставьте строки KEY=VALUE, затем Ctrl+D на новой строке
```

Что важно знать о пакетном режиме:
- принимаются `KEY=VALUE`, `export KEY=…`, кавычки и комментарии; имя ключа — заглавными буквами.
  Ошибочная строка (например, секрет без `KEY=`) сообщается **только номером**, без содержимого;
- пустое значение (`HIRIFY_KEY=`) **ничего не стирает** — текущее значение остаётся;
- недостающие пароли и `DATABASE_URL` генерируются; неверный `USER_TIMEZONE` заменяется поясом компьютера;
- `PUBLIC_BASE_URL` можно указать просто доменом (`jobs.example.com` → `https://jobs.example.com`),
  `CADDY_DOMAIN` выставится по нему. HTTPS-прокси Caddy при этом **не включается**: добавьте
  `COMPOSE_PROFILES=https` в файл или пройдите `make setup ARGS="-only web"` (или используйте свой nginx/Caddy);
- в конце — таблица ✅/❌; код выхода 1, если какой-то ключ не прошёл проверку.

Если `TELEGRAM_CHAT_ID` не нашёлся (не нажали Start или прошло больше 10 минут): `make setup ARGS="-only telegram"`.

### Проверка в любой момент

```bash
make check
```

Ничего не меняет. Проверяет ключи по сети, пароли, адреса, часовой пояс, наличие `master_cv.md`/`profile.md`
(и что это не образец «Alex Example»), `config/search.json` и права `600` на `.env` (или на файл из `ARGS="-env …"`). Выход 1, если есть ❌ — удобно перед `make up`/`make deploy`.

---

## Шаг 3. Поиск Hirify

Какие вакансии забирать, описывает `config/search.json` (личный, в `.gitignore`).

**Проще всего — через мастер** (шаг Hirify в `make setup`, отдельно: `make setup ARGS="-only hirify"`):
1. **до запуска мастера** создайте на [hirify.me](https://hirify.me) сохранённый поиск (ленту) с нужными фильтрами
   (если лент нет, мастер скажет об этом — создайте ленту и запустите `make setup ARGS="-only hirify"`);
2. мастер покажет ваши ленты с кратким описанием фильтров, вы выбираете номер;
3. мастер покажет, сколько вакансий лента находит за месяц и за неделю, и запишет `config/search.json`.

Переносятся все фильтры ленты, включая выключенные флажки (например, `show_no_salary=false` — «только с зарплатой»).
Сортировка, период и страница из ленты не переносятся: jobpilot сам забирает вакансии от новых к старым.

**Вручную:**

```bash
cp config/search.example.json config/search.json
```

и поправьте `filters` (параметры — те же, что в адресе поиска на сайте). Актуальное руководство по фильтрам
Hirify отдаёт сам — в репозиторий оно не входит, берите свежее с вашим ключом:

```bash
npx -y hirify-cli filter guide
# или без Node:
curl -s -H "Authorization: Bearer $HIRIFY_KEY" https://api.hirify.me/api/agent/filters/guide
```

Общие правила работы агента с API — в <https://hirify.me/agent-playbook.txt>.
Черновик фильтра удобно проверить через `POST /api/agent/filters/preview` (вернёт `meta.total`). Остальные поля:
`init_lookback_days` — за сколько дней забрать вакансии при первом запуске (14),
`init_period`/`periodic_period` — `day|three_days|week|month`.

Ориентир по объёму: ~1000 вакансий в месяц — нормально (Hirify даёт 1000 открытий вакансий в сутки,
jobpilot тратит не больше `HIRIFY_DAILY_READ_BUDGET=800`). Если лента находит десятки тысяч — сузьте фильтры:
каждая вакансия ещё и оценивается Claude за деньги.

После изменения файла на работающем экземпляре: `docker compose restart syncer` (на сервере — `make deploy`).

---

## Шаг 4. Локальный запуск

```bash
make check     # все пункты ✅ (⚠️ — допустимо)
make up        # собирает образ и поднимает postgres + все сервисы
make logs      # логи (S=syncer — один сервис)
```

Затем в Telegram у своего бота:
- `/start` — бот отвечает, значит токен и chat id верные;
- `/stats` — сколько вакансий синхронизировано и оценено (первая синхронизация идёт несколько минут);
- `/budget` — расход Claude и лимиты Hirify; `/sync` — синхронизировать сейчас;
- `/queue`, `/deferred` — очередь откликов и отложенные.

Как это работает: вакансия с оценкой ≥ `MATCH_THRESHOLD` (60) приходит карточкой → «Подготовить резюме» →
через ~1–2 минуты PDF → «Доработать» (пишете, что исправить) или «Принять» → контакты для отклика и ссылка на PDF.
Страница очереди: http://localhost:8080/queue (логин `ADMIN_USER`, пароль — в `.env`).

Остановить: `make down` (данные в томах Docker сохраняются).

---

## Шаг 5. Сервер

Нужен, чтобы бот работал круглосуточно, а ссылки на PDF открывались с телефона.

1. **Сервер** (Ubuntu 22.04+/Debian 12) с SSH-доступом по ключу. Один раз:
   ```bash
   ssh root@1.2.3.4 'curl -fsSL https://get.docker.com | sh && apt-get install -y rsync make'
   ssh root@1.2.3.4 'ufw allow OpenSSH && ufw allow 80,443/tcp && ufw allow 443/udp && ufw --force enable'
   ```
2. **DNS**: A-запись `jobs.ваш-домен → IP сервера` (подождите, пока `ping jobs.ваш-домен` покажет этот IP).
3. **Адрес в `.env`**: `make setup ARGS="-only web"` → введите домен `jobs.ваш-домен` и согласитесь включить HTTPS.
   Мастер пропишет `PUBLIC_BASE_URL=https://…`, `CADDY_DOMAIN` и `COMPOSE_PROFILES=https` (Caddy сам получит сертификат Let's Encrypt).
   Хотите локально оставить `localhost`? Держите отдельный файл для сервера:
   ```bash
   cp .env .env.server && chmod 600 .env.server
   make setup ARGS="-env .env.server -only web"
   ```
4. **Остановите локальный экземпляр** (`make down`): один бот не может работать в двух местах одновременно (ошибка 409).
5. **Выкладка**:
   ```bash
   make deploy SERVER=root@1.2.3.4                       # или ENV_FILE=.env.server
   ```
   Что происходит:
   - сначала `make check` по вашему env-файлу (пропустить: `SKIP_CHECK=1`);
   - код копируется `rsync` в `/opt/jobpilot` (`REMOTE_DIR=…`), папка получает права `700`;
   - отдельно копируются `resources/private/`, `config/search.json` и env-файл → `/opt/jobpilot/.env` с правами `600`;
   - на сервере собирается образ и запускается `docker compose up -d`. Личные файлы **не попадают в образ** —
     они подключаются в контейнеры только для чтения при запуске.
6. **Проверка**: `curl https://jobs.ваш-домен/healthz` → `ok`; в боте `/stats`; логи — `make deploy-logs SERVER=root@1.2.3.4 S=syncer`.

Обновление кода, резюме или ключей — снова `make deploy SERVER=…`. База и PDF на сервере (тома Docker) не трогаются.
Чтобы не писать `SERVER=` каждый раз, создайте `local.mk` (в `.gitignore`): `SERVER := root@1.2.3.4`.

Если на сервере уже есть nginx/Caddy — не включайте `COMPOSE_PROFILES=https`, а проксируйте домен на `127.0.0.1:8080`
(пример — `deploy/Caddyfile`).

---

## Шаг 6. Ротация и отзыв ключей

Общий порядок: **выпустить новый → `make setup ARGS="-only <шаг>"` → применить → отозвать старый.**
Применить: локально `make up`, на сервере `make deploy SERVER=…` (контейнеры пересоздаются с новым `.env`).

| Ключ | Новый | Отозвать старый |
|---|---|---|
| `ANTHROPIC_API_KEY` | Console → API Keys → Create Key; `make setup ARGS="-only anthropic"` | Console → API Keys → ⋯ → Delete/Disable |
| `TELEGRAM_BOT_TOKEN` | @BotFather → `/mybots` → бот → API Token → **Revoke current token** (старый перестаёт работать сразу, новый выдаётся тут же); `make setup ARGS="-only telegram"` | происходит в момент Revoke |
| `HIRIFY_KEY` | `npx -y hirify-cli api call keys.rotate --data '{"key_id":<id>}' --json` (новый ключ, старый живёт ещё недолго) или `keys.create`; `make setup ARGS="-only hirify"` | `npx -y hirify-cli api call keys.list --json` → id → `keys.revoke --data '{"key_id":<id>}'` |
| `ADMIN_PASSWORD` | удалите строку `ADMIN_PASSWORD=` из `.env` и запустите `make setup ARGS="-only web"` — сгенерируется новый | — |
| `POSTGRES_PASSWORD` | не меняйте без нужды: пароль задаётся базе при первом создании тома. Сменить: `ALTER USER` в `make psql`, затем новый пароль в `.env` | — |

**Если ключ утёк** (попал в git, чат, скриншот):
1. **Сразу отзовите** его (таблица выше) — до любых других действий. Удаление коммита ключ не спасает.
2. Выпустите новый и примените (`make setup …`, `make up`/`make deploy`).
3. Anthropic: проверьте Usage в Console на чужие траты. Hirify: `npx -y hirify-cli account show` — израсходованные лимиты.
   Telegram: после Revoke посторонний не сможет ни читать, ни писать от имени бота.
4. Если утёк весь `.env` — поменяйте все ключи и `ADMIN_PASSWORD`.

---

## Безопасность

- `.env`, `.env.*`, `*creds*.env`, `local.mk`, `resources/private/`, `config/search.json`, `data/`, `backups/` — в `.gitignore` и `.dockerignore`:
  не коммитятся и не попадают в образ. Перед `git push` форка всё равно посмотрите `git status`.
- **У каждого свои ключи.** Не делитесь `.env` и не используйте чужой бот: бот один на один экземпляр.
- **Бот отвечает только `TELEGRAM_CHAT_ID`.** Сообщения и кнопки из других чатов игнорируются (в логах sender — `foreign chat`).
- Ссылки на PDF содержат случайный неугадываемый токен; страница `/queue` закрыта логином и паролем.
- Траты ограничены дважды: `AI_BUDGET_USD` (jobpilot перестаёт звать Claude) и лимит в Anthropic Console.
- Мастер никогда не печатает ключи целиком; `.env` записывается с правами `600`.

---

## FAQ

**Бот молчит.**
`make check` — токен и chat id. Нажимали «Start» у **своего** бота? В логах `make logs S=sender` есть
`message from foreign chat ignored chat_id=…` — значит, chat id неверный: `make setup ARGS="-only telegram"`.
Вакансий пока нет — `/stats`: первая синхронизация и оценка занимают несколько минут.

**`409 Conflict` / «terminated by other getUpdates request».**
Бот запущен в двух местах (локально и на сервере) или мастер ждёт /start, пока работает sender.
Оставьте один экземпляр: `make down` локально или `docker compose stop sender` на время `make setup`.

**`AI budget exceeded` / в `/budget` бюджет исчерпан.**
Поднимите `AI_BUDGET_USD` (не больше реального баланса в Anthropic): `make setup ARGS="-only anthropic"` или правкой `.env`,
затем `make up` (на сервере `make deploy`). Вакансии, оценка которых упала из-за бюджета, верните в очередь:
`make retry-dead C=matcher` (на сервере: `ssh … 'cd /opt/jobpilot && make retry-dead C=matcher'`).
Резюме, не собранное из-за бюджета, запросите снова кнопкой «🔁 Повторить» под карточкой.

**Hirify: квота / `quota exhausted` / 401.**
Лимиты в сутки (UTC): 1000 открытий вакансий (jobpilot тратит до `HIRIFY_DAILY_READ_BUDGET=800`) и ~200 раскрытий
контактов (до `HIRIFY_DAILY_REVEAL_BUDGET=20`, тратится только на «Принять»). Остаток догружается на следующий день сам.
Текущее состояние — `/budget` в боте и `make check` (тариф, срок, лимиты). 401 — ключ отозван или истёк: новый ключ, `make setup ARGS="-only hirify"`.

**Все вакансии получают низкую оценку / приходит не то.**
Дополните `profile.md` (роли, грейд, дилбрейкеры) и `master_cv.md` (стек), затем `docker compose restart matcher cveditor` (на сервере — `make deploy`, он перезапускает их сам)
(на сервере `make deploy`). Порог — `MATCH_THRESHOLD`. Слишком широкий поиск — сузьте ленту (шаг 3).

**`make setup` без Go долго стартует.**
Первый запуск скачивает образ `golang:1.26` и зависимости в `./.cache` — дальше быстро.

**`env file .env not found` при `make up`.**
Сначала `make setup` (он создаёт `.env` из `.env.example`).

**Где поменять модель Claude, порог, интервал синхронизации?**
В `.env`: `MATCH_MODEL`, `CV_MODEL`, `MATCH_THRESHOLD`, `SYNC_INTERVAL` (описание — `.env.example`), затем `make up`.
