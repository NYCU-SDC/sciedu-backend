DROP TABLE IF EXISTS course_retired_ids;

DROP TABLE IF EXISTS idempotency_records;

ALTER TABLE pages
    DROP COLUMN IF EXISTS presentation;

ALTER TABLE courses
    DROP CONSTRAINT IF EXISTS courses_revision_positive,
    DROP CONSTRAINT IF EXISTS courses_preset_selection_valid,
    DROP CONSTRAINT IF EXISTS courses_preset_id_matches_selection;

ALTER TABLE courses
    DROP COLUMN IF EXISTS revision,
    DROP COLUMN IF EXISTS presentation,
    DROP COLUMN IF EXISTS preset_selection,
    DROP COLUMN IF EXISTS preset_id;
