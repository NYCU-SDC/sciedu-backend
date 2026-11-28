DROP TABLE IF EXISTS idempotency_records;

ALTER TABLE pages
    DROP COLUMN IF EXISTS presentation;

ALTER TABLE courses
    DROP CONSTRAINT IF EXISTS courses_revision_positive,
    DROP CONSTRAINT IF EXISTS courses_preset_selection_valid,
    DROP CONSTRAINT IF EXISTS courses_preset_id_matches_selection,
    DROP CONSTRAINT IF EXISTS courses_edit_blocked_reason_valid;

ALTER TABLE courses
    DROP COLUMN IF EXISTS revision,
    DROP COLUMN IF EXISTS presentation,
    DROP COLUMN IF EXISTS preset_selection,
    DROP COLUMN IF EXISTS preset_id,
    DROP COLUMN IF EXISTS edit_blocked_reason;
