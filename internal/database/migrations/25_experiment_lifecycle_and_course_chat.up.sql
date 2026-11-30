CREATE TYPE experiment_activation_history_state AS ENUM ('NEVER_ACTIVATED', 'ACTIVATED', 'UNCONFIRMED');
CREATE TYPE course_usage_state AS ENUM ('NEVER_USED', 'USED', 'UNCONFIRMED');

-- Existing rows keep the conservative default. The second default applies to future inserts.
ALTER TABLE experiments
    ADD COLUMN activation_history_state experiment_activation_history_state NOT NULL DEFAULT 'UNCONFIRMED',
    ADD COLUMN first_activated_at TIMESTAMPTZ,
    ADD CONSTRAINT experiments_first_activation_check
        CHECK (first_activated_at IS NULL OR activation_history_state = 'ACTIVATED');
ALTER TABLE experiments ALTER COLUMN activation_history_state SET DEFAULT 'NEVER_ACTIVATED';

ALTER TABLE courses
    ADD COLUMN usage_state course_usage_state NOT NULL DEFAULT 'UNCONFIRMED',
    ADD COLUMN first_used_at TIMESTAMPTZ,
    ADD CONSTRAINT courses_first_use_check
        CHECK (first_used_at IS NULL OR usage_state = 'USED');
ALTER TABLE courses ALTER COLUMN usage_state SET DEFAULT 'NEVER_USED';

-- Formal answers and progress require an active experiment. They prove activity
-- at an observed time, but cannot establish the time of the first activation.
WITH activity AS (
    SELECT experiment_id, created_at FROM answers
    UNION ALL
    SELECT experiment_id, created_at FROM page_progress
), last_activity AS (
    SELECT experiment_id, max(created_at) AS observed_at
    FROM activity
    GROUP BY experiment_id
), activation_evidence AS (
    SELECT e.id, e.status, a.observed_at
    FROM experiments e
    LEFT JOIN last_activity a ON a.experiment_id = e.id
    WHERE e.status = 'ACTIVE' OR a.experiment_id IS NOT NULL
), activated AS (
    UPDATE experiments e SET activation_history_state = 'ACTIVATED'
    FROM activation_evidence evidence
    WHERE e.id = evidence.id
    RETURNING e.id, evidence.status, evidence.observed_at
)
UPDATE courses SET usage_state = 'USED'
WHERE id IN (
    SELECT ec.course_id
    FROM experiment_courses ec
    JOIN activated a ON a.id = ec.experiment_id
    WHERE a.status = 'ACTIVE' OR ec.linked_at <= a.observed_at
);

ALTER TABLE messages
    ADD COLUMN error_code TEXT,
    ADD CONSTRAINT messages_failed_reply_error_code_check
        CHECK (error_code IS NULL OR (role = 'assistant' AND status = 'failed' AND btrim(error_code) <> ''));

ALTER TABLE chats ADD CONSTRAINT chats_id_user_unique UNIQUE (id, user_id);
ALTER TABLE pages ADD CONSTRAINT pages_course_id_id_unique UNIQUE (course_id, id);

CREATE TABLE course_chat_bindings (
    chat_id UUID PRIMARY KEY,
    user_id UUID NOT NULL,
    experiment_id UUID NOT NULL,
    course_id UUID NOT NULL,
    page_id UUID NOT NULL,
    UNIQUE (user_id, experiment_id, course_id, page_id),
    FOREIGN KEY (chat_id, user_id) REFERENCES chats (id, user_id) ON DELETE CASCADE,
    FOREIGN KEY (experiment_id, course_id) REFERENCES experiment_courses (experiment_id, course_id) ON DELETE RESTRICT,
    FOREIGN KEY (course_id, page_id) REFERENCES pages (course_id, id) ON DELETE RESTRICT
);
CREATE INDEX course_chat_bindings_experiment_course_idx ON course_chat_bindings (experiment_id, course_id);
CREATE INDEX course_chat_bindings_course_page_idx ON course_chat_bindings (course_id, page_id);

-- The table represents PUT /experiments/{experimentId}/courses/{courseId}/replacement.
-- Keep the original path IDs and successful 200 response after the association changes.
CREATE TABLE experiment_course_replacement_operations (
    actor_id UUID NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    experiment_id UUID NOT NULL,
    original_course_id UUID NOT NULL,
    idempotency_key UUID NOT NULL,
    request_hash BYTEA NOT NULL CHECK (octet_length(request_hash) = 32),
    response_body JSONB NOT NULL CHECK (jsonb_typeof(response_body) = 'object'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL DEFAULT (now() + interval '24 hours'),
    PRIMARY KEY (actor_id, experiment_id, original_course_id, idempotency_key),
    CHECK (expires_at >= created_at + interval '24 hours')
);
CREATE INDEX experiment_course_replacement_expiry_idx ON experiment_course_replacement_operations (expires_at);
