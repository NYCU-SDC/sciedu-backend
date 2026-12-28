-- Idempotency replay records for v2 document writes (editor save, copy, status).
-- Scope = actor + HTTP method + resource path + key. Prune by age (retain >= 24h).
CREATE TABLE IF NOT EXISTS idempotency_records (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    actor_id            UUID NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    method              TEXT NOT NULL,
    path                TEXT NOT NULL,
    idempotency_key     UUID NOT NULL,
    request_fingerprint TEXT NOT NULL,
    status              TEXT NOT NULL DEFAULT 'IN_PROGRESS',
    response_status     INT,
    response_body       BYTEA, -- exact response bytes for verbatim idempotent replay

    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT idempotency_records_status_valid
        CHECK (status IN ('IN_PROGRESS', 'COMPLETED')),
    CONSTRAINT idempotency_records_completed_has_response
        CHECK (status <> 'COMPLETED' OR response_status IS NOT NULL),
    CONSTRAINT idempotency_records_scope_key_unique
        UNIQUE (actor_id, method, path, idempotency_key)
);

CREATE INDEX IF NOT EXISTS idempotency_records_created_at_idx
    ON idempotency_records (created_at);

-- Retired page/block ids: a removed id must not be reused by a later save.
CREATE TABLE IF NOT EXISTS course_retired_ids (
    course_id  UUID NOT NULL REFERENCES courses (id) ON DELETE CASCADE,
    retired_id UUID NOT NULL,
    retired_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (course_id, retired_id)
);

ALTER TABLE idempotency_records ADD COLUMN pending_content_ids uuid[] NOT NULL DEFAULT '{}';
CREATE TABLE page_context_texts (
    page_id uuid NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    text_content_id uuid NOT NULL REFERENCES contents(id),
    PRIMARY KEY (page_id, text_content_id)
);
CREATE TABLE media_resource_lifecycle (
    content_id uuid PRIMARY KEY REFERENCES contents(id) ON DELETE CASCADE,
    orphaned_at timestamptz NOT NULL,
    retired_at timestamptz
);
CREATE TABLE course_resource_state (
    course_id uuid PRIMARY KEY REFERENCES courses(id) ON DELETE CASCADE,
    revision bigint NOT NULL DEFAULT 1,
    schema_version integer NOT NULL DEFAULT 1,
    usage_state text NOT NULL DEFAULT 'NEVER_USED'
);
