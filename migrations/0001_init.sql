-- jobpilot schema v1. Shared contract for every service. Change only with a new migration.

-- One sync pass against Hirify (initial backfill or a periodic poll).
CREATE TABLE sync_runs (
    id            BIGSERIAL PRIMARY KEY,
    kind          TEXT        NOT NULL CHECK (kind IN ('init', 'periodic', 'manual')),
    period        TEXT        NOT NULL,            -- hirify period filter used: day|three_days|week|month
    cutoff_at     TIMESTAMPTZ,                     -- client-side cutoff on vacancy created_at (init sync)
    started_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at   TIMESTAMPTZ,
    pages         INT         NOT NULL DEFAULT 0,
    cards_seen    INT         NOT NULL DEFAULT 0,
    new_vacancies INT         NOT NULL DEFAULT 0,
    reads_used    INT         NOT NULL DEFAULT 0,
    status        TEXT        NOT NULL DEFAULT 'running' CHECK (status IN ('running', 'done', 'failed', 'partial')),
    error         TEXT
);

-- Vacancies synced from Hirify. idempotency_key = 'hirify:<vacancy_id>' guarantees no duplicates.
CREATE TABLE vacancies (
    id                BIGSERIAL PRIMARY KEY,
    idempotency_key   TEXT        NOT NULL UNIQUE,
    hirify_id         BIGINT      NOT NULL UNIQUE,
    slug              TEXT        NOT NULL,
    title             TEXT        NOT NULL,
    company           TEXT,
    url               TEXT,                         -- public hirify page
    card              JSONB       NOT NULL,         -- compact card as returned by search
    details           JSONB,                        -- full vacancies.read payload (data)
    description       TEXT,
    can_apply_directly BOOLEAN    NOT NULL DEFAULT false,
    published_at      TIMESTAMPTZ,                  -- hirify created_at
    hirify_updated_at TIMESTAMPTZ,
    first_synced_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_synced_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    details_synced_at TIMESTAMPTZ,
    content_hash      TEXT,                         -- sha256 of title+description, to detect edits
    first_sync_run_id BIGINT REFERENCES sync_runs(id),
    -- lifecycle: pending_details -> detailed -> scored -> (approved|rejected) -> sent -> deferred|preparing -> cv_review -> accepted
    status            TEXT        NOT NULL DEFAULT 'pending_details',
    contacts          JSONB,                        -- vacancies.reveal payload (only after Accept)
    revealed_at       TIMESTAMPTZ
);
CREATE INDEX vacancies_status_idx ON vacancies (status);
CREATE INDEX vacancies_published_idx ON vacancies (published_at DESC);

-- AI match result, one per vacancy (re-scoring overwrites via upsert).
CREATE TABLE matches (
    id            BIGSERIAL PRIMARY KEY,
    vacancy_id    BIGINT      NOT NULL UNIQUE REFERENCES vacancies(id) ON DELETE CASCADE,
    score         INT         NOT NULL CHECK (score BETWEEN 0 AND 100),
    approved      BOOLEAN     NOT NULL,            -- score >= threshold and no deal-breaker
    verdict       TEXT        NOT NULL,            -- one-line verdict
    summary       TEXT        NOT NULL,            -- short overview why it fits
    pros          JSONB       NOT NULL DEFAULT '[]',
    cons          JSONB       NOT NULL DEFAULT '[]',
    nuances       JSONB       NOT NULL DEFAULT '[]',   -- risks / things to clarify
    dealbreakers  JSONB       NOT NULL DEFAULT '[]',
    model         TEXT        NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Telegram messages tied to a vacancy, so every reply/callback maps to exactly one vacancy.
CREATE TABLE tg_messages (
    id            BIGSERIAL PRIMARY KEY,
    chat_id       BIGINT      NOT NULL,
    message_id    BIGINT      NOT NULL,
    vacancy_id    BIGINT      NOT NULL REFERENCES vacancies(id) ON DELETE CASCADE,
    cv_version_id BIGINT,
    kind          TEXT        NOT NULL CHECK (kind IN ('card', 'defer_prompt', 'cv', 'refine_prompt', 'accepted', 'info')),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (chat_id, message_id)
);
CREATE INDEX tg_messages_vacancy_idx ON tg_messages (vacancy_id);

-- An open question to the user ("why defer?", "what to fix?"), answered by a reply to prompt_message_id.
CREATE TABLE pending_inputs (
    id                BIGSERIAL PRIMARY KEY,
    chat_id           BIGINT      NOT NULL,
    kind              TEXT        NOT NULL CHECK (kind IN ('defer_reason', 'refine_feedback')),
    vacancy_id        BIGINT      NOT NULL REFERENCES vacancies(id) ON DELETE CASCADE,
    cv_version_id     BIGINT,
    prompt_message_id BIGINT      NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at       TIMESTAMPTZ
);
CREATE INDEX pending_inputs_open_idx ON pending_inputs (chat_id) WHERE resolved_at IS NULL;

CREATE TABLE deferrals (
    id          BIGSERIAL PRIMARY KEY,
    vacancy_id  BIGINT      NOT NULL REFERENCES vacancies(id) ON DELETE CASCADE,
    reason      TEXT,                               -- NULL until the user answers
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Every generated CV, one row per iteration.
CREATE TABLE cv_versions (
    id            BIGSERIAL PRIMARY KEY,
    vacancy_id    BIGINT      NOT NULL REFERENCES vacancies(id) ON DELETE CASCADE,
    version       INT         NOT NULL,
    feedback      TEXT,                             -- user feedback that produced this version (NULL for v1)
    content       JSONB       NOT NULL,             -- structured CV document (cvrender.Document)
    tex           TEXT        NOT NULL,
    pdf_path      TEXT        NOT NULL,             -- path inside STORAGE_DIR
    pages         INT         NOT NULL,
    public_token  TEXT        NOT NULL UNIQUE,      -- unguessable token for public download
    model         TEXT        NOT NULL,
    status        TEXT        NOT NULL DEFAULT 'review' CHECK (status IN ('review', 'accepted', 'superseded')),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (vacancy_id, version)
);

-- The "ready to apply" queue: accepted CV + contacts; processed manually by the user.
CREATE TABLE apply_queue (
    id            BIGSERIAL PRIMARY KEY,
    vacancy_id    BIGINT      NOT NULL UNIQUE REFERENCES vacancies(id) ON DELETE CASCADE,
    cv_version_id BIGINT      NOT NULL REFERENCES cv_versions(id),
    status        TEXT        NOT NULL DEFAULT 'todo' CHECK (status IN ('todo', 'applied', 'dropped')),
    accepted_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    applied_at    TIMESTAMPTZ
);

-- Claude API spend ledger; the budget guard sums it.
CREATE TABLE ai_usage (
    id                  BIGSERIAL PRIMARY KEY,
    service             TEXT        NOT NULL,
    purpose             TEXT        NOT NULL,       -- match|cv_generate|cv_refine|cv_shorten
    vacancy_id          BIGINT,
    model               TEXT        NOT NULL,
    input_tokens        INT         NOT NULL DEFAULT 0,
    output_tokens       INT         NOT NULL DEFAULT 0,
    cache_read_tokens   INT         NOT NULL DEFAULT 0,
    cache_write_tokens  INT         NOT NULL DEFAULT 0,
    cost_usd            NUMERIC(12,6) NOT NULL DEFAULT 0,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Hirify metered usage (reads/reveals) per day, so the syncer never exceeds the daily allowance.
CREATE TABLE hirify_usage (
    day        DATE NOT NULL,
    action     TEXT NOT NULL,                       -- read|reveal
    used       INT  NOT NULL DEFAULT 0,
    PRIMARY KEY (day, action)
);

-- Event bus on Postgres (transactional outbox + per-consumer deliveries + LISTEN/NOTIFY).
CREATE TABLE events (
    id          BIGSERIAL PRIMARY KEY,
    topic       TEXT        NOT NULL,
    dedup_key   TEXT        UNIQUE,                 -- optional idempotency for publishers
    payload     JSONB       NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE deliveries (
    id           BIGSERIAL PRIMARY KEY,
    event_id     BIGINT      NOT NULL REFERENCES events(id) ON DELETE CASCADE,
    consumer     TEXT        NOT NULL,
    status       TEXT        NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'processing', 'done', 'dead')),
    attempts     INT         NOT NULL DEFAULT 0,
    run_after    TIMESTAMPTZ NOT NULL DEFAULT now(),
    locked_until TIMESTAMPTZ,
    last_error   TEXT,
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (event_id, consumer)
);
CREATE INDEX deliveries_ready_idx ON deliveries (consumer, run_after) WHERE status IN ('pending', 'processing');

-- Small key/value state (e.g. last successful periodic sync time).
CREATE TABLE kv (
    key        TEXT PRIMARY KEY,
    value      JSONB NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
