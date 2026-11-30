-- Read contract owned by the material editor migration.
ALTER TABLE courses ADD COLUMN IF NOT EXISTS preset_selection TEXT NOT NULL DEFAULT 'UNSELECTED';
ALTER TABLE courses ADD COLUMN IF NOT EXISTS preset_id TEXT;
ALTER TABLE pages ADD COLUMN IF NOT EXISTS presentation JSONB;
