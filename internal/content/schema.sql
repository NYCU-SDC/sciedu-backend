CREATE TYPE content_type AS ENUM ('TEXT', 'MEDIA');

CREATE TABLE IF NOT EXISTS contents (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    type content_type NOT NULL,
    content TEXT NOT NULL,       /* string if text, filepath if media */
    creator_id UUID REFERENCES users(id) ON DELETE SET NULL,
    legacy_shared boolean NOT NULL DEFAULT false
);

CREATE TABLE material_images (
    content_id UUID PRIMARY KEY REFERENCES contents(id) ON DELETE CASCADE,
    mime_type TEXT NOT NULL,
    size_bytes BIGINT NOT NULL,
    width INTEGER NOT NULL,
    height INTEGER NOT NULL,
    sha256 TEXT NOT NULL
);
