CREATE TYPE course_status AS ENUM ('DRAFT', 'PUBLISHED', 'ARCHIVED');

CREATE TABLE courses (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    code VARCHAR(100) NOT NULL,
    title VARCHAR(200) NOT NULL,
    description VARCHAR(4000),
    status course_status NOT NULL DEFAULT 'DRAFT',
    revision BIGINT NOT NULL DEFAULT 1,
    presentation JSONB,
    preset_selection TEXT NOT NULL DEFAULT 'UNSELECTED',
    preset_id TEXT,
    edit_blocked_reason TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT courses_code_not_empty CHECK (btrim(code) <> ''),
    CONSTRAINT courses_title_not_empty CHECK (btrim(title) <> ''),
    CONSTRAINT courses_revision_positive CHECK (revision >= 1),
    CONSTRAINT courses_preset_selection_valid
        CHECK (preset_selection IN ('UNSELECTED', 'LEGACY_UNCONFIRMED', 'SELECTED')),
    CONSTRAINT courses_preset_id_matches_selection
        CHECK (
            (preset_selection = 'SELECTED' AND preset_id IS NOT NULL)
            OR (preset_selection <> 'SELECTED' AND preset_id IS NULL)
        ),
    CONSTRAINT courses_edit_blocked_reason_valid
        CHECK (edit_blocked_reason IS NULL
            OR edit_blocked_reason IN ('FORMALLY_USED', 'LEGACY_USAGE_UNCONFIRMED'))
);

CREATE UNIQUE INDEX courses_code_lower_unique
ON courses (lower(code));
