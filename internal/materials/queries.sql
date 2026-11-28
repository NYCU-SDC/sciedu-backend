-- name: GetCourseDocumentHeader :one
-- v2 header fields for the editor snapshot and write-path revision/editability checks.
SELECT id, code, title, description, status, revision,
       presentation, preset_selection, preset_id, edit_blocked_reason,
       created_at, updated_at
FROM courses
WHERE id = $1;

-- name: BumpCourseRevision :one
-- Optimistic lock: advances revision by one only when the caller's expected
-- revision still matches. No row returned means a concurrent write won.
UPDATE courses
SET revision = revision + 1,
    updated_at = now()
WHERE id = $1 AND revision = $2
RETURNING id, revision;

-- name: InsertIdempotencyRecord :one
-- Claims a key for an in-flight request. Unique-violation on the scope means the
-- key is already in use (replay or conflict); the caller then reads the record.
INSERT INTO idempotency_records (actor_id, method, path, idempotency_key, request_fingerprint)
VALUES ($1, $2, $3, $4, $5)
RETURNING id, actor_id, method, path, idempotency_key, request_fingerprint,
          status, response_status, response_body, created_at, updated_at;

-- name: GetIdempotencyRecord :one
SELECT id, actor_id, method, path, idempotency_key, request_fingerprint,
       status, response_status, response_body, created_at, updated_at
FROM idempotency_records
WHERE actor_id = $1 AND method = $2 AND path = $3 AND idempotency_key = $4;

-- name: CompleteIdempotencyRecord :one
-- Stores the final response so a later same-key request replays it.
UPDATE idempotency_records
SET status = 'COMPLETED',
    response_status = $2,
    response_body = $3,
    updated_at = now()
WHERE id = $1
RETURNING id, status, response_status, response_body, updated_at;

-- name: ListPagesForDocument :many
SELECT id, title, display_order, presentation, created_at, updated_at
FROM pages
WHERE course_id = $1
ORDER BY display_order;

-- name: ListBlocksForDocument :many
SELECT b.id, b.page_id, b.content_id, b.question_id, b.display_order, b.required, b.created_at, b.updated_at
FROM page_blocks b
JOIN pages p ON p.id = b.page_id
WHERE p.course_id = $1
ORDER BY b.page_id, b.display_order;

-- name: ListContentsByIDs :many
SELECT id, type, content
FROM contents
WHERE id = ANY($1::uuid[]);

-- name: ListQuestionsByIDs :many
SELECT id, content, type
FROM questions
WHERE id = ANY($1::uuid[]);

-- name: ListOptionsByQuestionIDs :many
SELECT id, question_id, content, label
FROM options
WHERE question_id = ANY($1::uuid[])
ORDER BY question_id, label;
