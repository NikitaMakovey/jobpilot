# jobpilot: architecture and implementation plan

A single Go monorepo (module `jobpilot`): several services, one image, one Postgres.
Pipeline: Hirify → syncer → matcher (Claude) → Telegram sender → cv-editor (Claude + LaTeX) → Telegram → apply queue.

## Decisions

| Topic | Decision | Why |
|---|---|---|
| Language | Go 1.26, one module, `cmd/<service>` + `internal/*` | one repo, shared contracts, one Docker image |
| Event bus | Postgres: `events` + per-consumer `deliveries`, `FOR UPDATE SKIP LOCKED`, `LISTEN/NOTIFY` wake-ups, retries with backoff, dead-letter after 8 attempts | one server, no extra broker; events published in the same transaction as the data (transactional outbox) so nothing is lost or duplicated |
| Hirify | REST `https://api.hirify.me/api/agent/*`, `Authorization: Bearer $HIRIFY_KEY` | same capabilities as the CLI, no Node in the image |
| Search | `config/search.json` (gitignored, per user) = one of the user's saved Hirify feeds, written by `make setup`; template `config/search.example.json` | the user's own choice; matcher judges location/relocation against `profile.md` |
| Idempotency | `vacancies.idempotency_key = 'hirify:<vacancy_id>'` UNIQUE + `ON CONFLICT` | no duplicates across init/periodic runs |
| Hirify quota | vacancy read = 1 open (1000/day, repeats same day free). Budget `HIRIFY_DAILY_READ_BUDGET` (800) tracked in `hirify_usage`; backlog `pending_details` drains next day. Reveal (scarce, 200) ONLY on "Accept" | init sync of a month is ~950 reads ≈ whole day; must pace |
| Init sync | `period=month`, newest first, page until a card's `created_at` < now − `init_lookback_days` (14) | Hirify periods are day/three_days/week/month only |
| Periodic sync | every `SYNC_INTERVAL` (30m), `period=day` widened to `three_days`/`week`/`month` when the last done/partial run is older than the window (catch-up after downtime, `syncer.CatchUpPeriod`), stop paging when a whole page is already known | catches new vacancies; ~5000 req/day ceiling is far away |
| Claude | `anthropic-sdk-go`; matching `claude-sonnet-5-5`, CV `claude-opus-5-5`; master CV in a cached system block (prompt caching); structured output via forced tool use; every call recorded in `ai_usage`; hard stop at `AI_BUDGET_USD` (90 of 100) | ~$0.02/vacancy match, ~$0.15–0.30 per CV iteration |
| CV | Claude returns a structured `cvrender.Document` (JSON), Go renders awesome-cv LaTeX via `text/template` with LaTeX escaping, `tectonic` compiles, page count checked; if >1 page Claude shortens (≤3 retries) | Claude never writes raw LaTeX → always compiles; one page guaranteed |
| Telegram | long polling (no inbound port needed), only `TELEGRAM_CHAT_ID` accepted; every message for a vacancy is a reply to that vacancy's card; inline buttons carry `action:vacancyID[:cvVersionID]`; "why/what to fix" asked with ForceReply and resolved by `reply_to_message_id` → `pending_inputs` | replies never mix between vacancies |
| Public CV | `web` service: `GET /cv/{token}/<Name>_CV.pdf` (32-byte random token, file name from the CV's name), `/queue` (basic auth) | user downloads CV + contact from anywhere |

## Flow and statuses (`vacancies.status`)

```
syncer:   card → INSERT (pending_details) → vacancies.read → detailed   → event vacancies.synced
matcher:  detailed → scored(rejected) | approved                         → event match.approved (score ≥ 60)
sender:   approved → sent  (card + [Подготовить резюме] [Отложить])
          Отложить → deferred, ForceReply "Почему?" → deferrals.reason
          Подготовить → preparing                                        → event cv.requested
cv-editor: preparing → cv_review (cv_versions v1, PDF)                   → event cv.ready
sender:   PDF reply under the card + [Принять] [Доработать]
          Доработать → ForceReply "Что не так?" (CV keeps [Принять] [↩️ Отмена]) → feedback → event cv.requested (base=vN, dedup cvref:<cv>:<pending_input>)
cv-editor: failure → cv.failed; vacancy → cv_review if a version is still in review, else cv_failed
          (also via the consumer OnDead hook when the delivery died on lease expiry)
sender:   cv.failed with a review version → restore [Принять] [Доработать] on it + [🔁 Повторить правки] (rref:<request event>)
          cv.failed without one → cv_failed, card gets [🔁 Повторить] [⏸ Отложить]
          Принять → accepted: reveal contacts (1 reveal), apply_queue row, message with public PDF link + contacts + vacancy link
```

## Services (`cmd/*`)

| Binary | Role |
|---|---|
| `migrate` | applies `migrations/*.sql` (embedded) |
| `syncer` | init sync on first start, then periodic; detail reads within budget; publishes `vacancies.synced` |
| `matcher` | consumes `vacancies.synced`; Claude scoring; publishes `match.approved` |
| `sender` | Telegram bot: cards, buttons, replies, `/stats /queue /deferred /sync /budget`; consumes `match.approved`, `cv.ready`, `cv.failed`; publishes `cv.requested` |
| `cveditor` | consumes `cv.requested`; Claude + LaTeX + tectonic; publishes `cv.ready`/`cv.failed` |
| `web` | public CV download, `/queue`, `/healthz` |

## Foundation APIs (implemented first; services code against these)

```go
// internal/db
func Open(ctx context.Context, url string) (*pgxpool.Pool, error)
func Migrate(ctx context.Context, pool *pgxpool.Pool) error          // embedded migrations, tracked in schema_migrations
// migrations are embedded from package jobpilot/migrations (migrations/embed.go: //go:embed *.sql)

// internal/events
type Querier interface { Exec(...); Query(...); QueryRow(...) }      // pgx.Tx or *pgxpool.Pool
func Publish(ctx context.Context, q Querier, topic string, payload any, dedupKey string) (eventID int64, err error) // inserts event + deliveries per Subscriptions; NOTIFY in same tx; dedupKey "" = none; duplicate dedupKey = no-op, returns 0,nil
type Handler func(ctx context.Context, ev Event) error              // return error => retry with backoff; events.Permanent(err) => dead immediately
type Event struct { ID int64; Topic string; Payload json.RawMessage; Attempt int; CreatedAt time.Time }
func (e Event) Decode(v any) error
type Consumer struct { Pool *pgxpool.Pool; Name string; Handler Handler; Concurrency int; MaxAttempts int; Logger *slog.Logger }
func (c *Consumer) Run(ctx context.Context) error                    // blocks; LISTEN + poll fallback every 5s; lease (locked_until) recovery

// internal/budget
type Ledger struct{ Pool *pgxpool.Pool; LimitUSD float64 }
func (l *Ledger) Record(ctx context.Context, u claude.Usage) error   // implements claude.Recorder
func (l *Ledger) Spent(ctx context.Context) (float64, error)
func HirifyTake(ctx context.Context, q events.Querier, action string, limit int) (bool, error)  // atomically increments today's (UTC) counter if < limit
func HirifyUsedToday(ctx context.Context, q events.Querier, action string) (int, error)

// internal/claude
type Usage struct { Service, Purpose, Model string; VacancyID int64; InputTokens, OutputTokens, CacheReadTokens, CacheWriteTokens int; CostUSD float64 }
type Recorder interface { Record(ctx context.Context, u Usage) error; Spent(ctx context.Context) (float64, error) }
type Client struct { ... }  func New(apiKey string, rec Recorder, budgetUSD float64, service string) *Client
var ErrBudgetExceeded error
// StructuredCall: system blocks (first one(s) cached), user message, a JSON schema for the forced tool, returns raw JSON of the tool input.
type Request struct { Model, Purpose string; VacancyID int64; System []SystemBlock; User string; ToolName, ToolDescription string; Schema map[string]any; MaxTokens int }
type SystemBlock struct { Text string; Cache bool }
func (c *Client) Structured(ctx context.Context, r Request, out any) (Usage, error)
func Cost(model string, in, out, cacheRead, cacheWrite int) float64

// internal/hirify
type Client struct{...}  func New(baseURL, key string) *Client       // rate limiter: 1 search/sec, retries on 429 (Retry-After) and 5xx for reads only
type Card struct { VacancyID int64; Slug, Title string; ...; Raw json.RawMessage }
type Vacancy struct { VacancyID int64; Slug, Title, Company, URL, Description string; CanApplyDirectly bool; CreatedAt, UpdatedAt time.Time; Raw json.RawMessage; ... }
type Page struct { Cards []Card; Total, Page, LastPage int }
func (c *Client) Search(ctx context.Context, filters map[string]string, page, perPage int) (Page, error)   // GET /api/agent/vacancies?<filters>&page&per_page
func (c *Client) Read(ctx context.Context, vacancyID int64) (Vacancy, Quota, error)                       // GET /api/agent/vacancies/{id}
func (c *Client) Reveal(ctx context.Context, vacancyID int64) (json.RawMessage, error)                    // POST /api/agent/vacancies/{id}/reveal
func (c *Client) Account(ctx context.Context) (Account, error)                                            // GET /api/agent/me
var ErrQuotaExhausted error
```

## What each user provides

HIRIFY_KEY, ANTHROPIC_API_KEY, TELEGRAM_BOT_TOKEN + TELEGRAM_CHAT_ID (all via `make setup`), optionally a server with Docker and a domain for HTTPS links, and the user's own files in resources/private (`make init-resources`). Full flow: docs/SETUP.md.
