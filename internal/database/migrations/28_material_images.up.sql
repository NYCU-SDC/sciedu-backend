-- Provisional migration number. Reconcile with parallel work before deployment.
CREATE TABLE material_images (
    content_id UUID PRIMARY KEY REFERENCES contents(id) ON DELETE CASCADE,
    mime_type TEXT NOT NULL,
    size_bytes BIGINT NOT NULL,
    width INTEGER NOT NULL,
    height INTEGER NOT NULL,
    sha256 TEXT NOT NULL
);
