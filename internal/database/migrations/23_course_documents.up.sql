-- v2 course document: optimistic-lock revision, course/page presentation,
-- preset selection, editability lock, and idempotency replay records.

ALTER TABLE courses
    ADD COLUMN IF NOT EXISTS revision BIGINT NOT NULL DEFAULT 1,
    ADD COLUMN IF NOT EXISTS presentation JSONB,
    ADD COLUMN IF NOT EXISTS preset_selection TEXT NOT NULL DEFAULT 'UNSELECTED',
    ADD COLUMN IF NOT EXISTS preset_id TEXT;

ALTER TABLE courses
    ADD CONSTRAINT courses_revision_positive CHECK (revision >= 1),
    ADD CONSTRAINT courses_preset_selection_valid
        CHECK (preset_selection IN ('UNSELECTED', 'LEGACY_UNCONFIRMED', 'SELECTED')),
    ADD CONSTRAINT courses_preset_id_matches_selection
        CHECK (
            (preset_selection = 'SELECTED' AND preset_id IS NOT NULL)
            OR (preset_selection <> 'SELECTED' AND preset_id IS NULL)
        );

ALTER TABLE pages
    ADD COLUMN IF NOT EXISTS presentation JSONB;

-- Idempotency replay: scope = actor + HTTP method + resource path + key.
-- A matching request replays response_body; a different request under the same
-- key conflicts. status drives REQUEST_IN_PROGRESS vs replay. Prune by age
-- (retain >= 24h) out of band.
CREATE TABLE IF NOT EXISTS idempotency_records (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    actor_id            UUID NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    method              TEXT NOT NULL,
    path                TEXT NOT NULL,
    idempotency_key     UUID NOT NULL,
    request_fingerprint TEXT NOT NULL,
    status              TEXT NOT NULL DEFAULT 'IN_PROGRESS',
    response_status     INT,
    response_body       JSONB,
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

-- Retired page/block ids: once a document save removes an id, it must not be
-- reused by a later save of the same course ("reuse after deletion").
CREATE TABLE IF NOT EXISTS course_retired_ids (
    course_id  UUID NOT NULL REFERENCES courses (id) ON DELETE CASCADE,
    retired_id UUID NOT NULL,
    retired_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (course_id, retired_id)
);
