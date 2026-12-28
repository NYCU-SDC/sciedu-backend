-- name: CreateOwnedMediaContent :one
INSERT INTO contents (type, content, creator_id)
VALUES ('MEDIA', $1, $2)
RETURNING id, type, content, creator_id, legacy_shared;

-- name: CreateMaterialImage :exec
INSERT INTO material_images (content_id, mime_type, size_bytes, width, height, sha256)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: GetMaterialImage :one
SELECT * FROM material_images WHERE content_id = $1;
