-- A 147 database at versions 27-31 skipped migration 25. Replay its DDL
-- only on that path. Never manufacture first-use timestamps from old status.
LOCK TABLE experiments, courses, experiment_courses IN SHARE ROW EXCLUSIVE MODE;
DO $repair$
BEGIN
IF to_regclass('course_chat_bindings') IS NULL THEN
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

    -- Migration 29 explicitly classified new rows after its historical backfill.
    UPDATE experiments e SET activation_history_state='NEVER_ACTIVATED'
    FROM experiment_resource_usage u WHERE u.experiment_id=e.id AND u.usage_state='NEVER_USED'
      AND e.activation_history_state='UNCONFIRMED';
    UPDATE courses c SET usage_state='NEVER_USED' FROM course_resource_state s
    WHERE s.course_id=c.id AND s.usage_state='NEVER_USED' AND c.usage_state='UNCONFIRMED';
END IF;
END $repair$;

UPDATE experiments e SET activation_history_state='ACTIVATED'
FROM experiment_resource_usage u WHERE u.experiment_id=e.id AND u.usage_state='USED';
UPDATE courses c SET usage_state='USED'
FROM course_resource_state s WHERE s.course_id=c.id AND s.usage_state='USED';
UPDATE courses SET preset_selection='LEGACY_UNCONFIRMED'
WHERE usage_state <> 'NEVER_USED' AND preset_selection='UNSELECTED' AND presentation IS NULL;
DROP TRIGGER protect_linked_course_resource ON experiment_courses;
DROP FUNCTION protect_linked_course_resource();
DROP TRIGGER record_experiment_resource_usage ON experiments;
DROP FUNCTION record_experiment_resource_usage();
DROP TRIGGER init_course_resource_state ON courses;
DROP FUNCTION init_course_resource_state();
DROP TABLE experiment_resource_usage;
DROP TABLE course_resource_state;

-- Keep older SQL writers on the same authoritative state as the service.
CREATE FUNCTION freeze_course_usage() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status='ACTIVE' THEN
        IF NEW.activation_history_state='NEVER_ACTIVATED' THEN NEW.first_activated_at := now(); END IF;
        NEW.activation_history_state := 'ACTIVATED';
        PERFORM c.id FROM courses c JOIN experiment_courses ec ON ec.course_id=c.id
            WHERE ec.experiment_id=NEW.id ORDER BY c.id FOR UPDATE OF c;
        UPDATE courses c SET usage_state='USED',
            first_used_at=CASE WHEN c.usage_state='NEVER_USED' THEN now() ELSE c.first_used_at END
        FROM experiment_courses ec WHERE ec.experiment_id=NEW.id AND ec.course_id=c.id AND c.usage_state<>'USED';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER freeze_course_usage BEFORE INSERT OR UPDATE OF status ON experiments
FOR EACH ROW EXECUTE FUNCTION freeze_course_usage();

CREATE FUNCTION inherit_course_usage() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE history experiment_activation_history_state;
BEGIN
    SELECT activation_history_state INTO history FROM experiments WHERE id=NEW.experiment_id FOR UPDATE;
    IF history='ACTIVATED' THEN
        UPDATE courses SET usage_state='USED' WHERE id=NEW.course_id AND usage_state<>'USED';
    ELSIF history='UNCONFIRMED' THEN
        UPDATE courses SET usage_state='UNCONFIRMED' WHERE id=NEW.course_id AND usage_state='NEVER_USED';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER inherit_course_usage BEFORE INSERT OR UPDATE OF experiment_id,course_id ON experiment_courses
FOR EACH ROW EXECUTE FUNCTION inherit_course_usage();
