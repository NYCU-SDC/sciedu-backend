-- name: LockDocumentCourse :one
-- Serialize editor snapshots and writes with legacy page and block mutations.
SELECT id FROM courses WHERE id = $1 FOR UPDATE;

-- name: GetCourseDocumentHeader :one
-- v2 header fields for the editor snapshot and write-path revision/editability checks.
SELECT id, code, title, description, status, revision,
       presentation, preset_selection, preset_id,
       created_at, updated_at
FROM courses
WHERE id = $1;

-- name: BumpCourseRevision :one
-- Optimistic lock: bumps revision only when expectedRevision matches; no row = conflict.
UPDATE courses
SET revision = revision + 1,
    updated_at = now()
WHERE id = $1 AND revision = $2
RETURNING id, revision;

-- name: InsertIdempotencyRecord :one
-- Claims a key; a unique violation means it is already in use (caller reads the record).
INSERT INTO idempotency_records (actor_id, method, path, idempotency_key, request_fingerprint, pending_content_ids)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id, actor_id, method, path, idempotency_key, request_fingerprint,
          status, response_status, response_body, created_at, updated_at, pending_content_ids;

-- name: GetIdempotencyRecord :one
SELECT id, actor_id, method, path, idempotency_key, request_fingerprint,
       status, response_status, response_body, created_at, updated_at, pending_content_ids
FROM idempotency_records
WHERE actor_id = $1 AND method = $2 AND path = $3 AND idempotency_key = $4;

-- name: CompleteIdempotencyRecord :one
-- Stores the final response so a later same-key request replays it.
UPDATE idempotency_records
SET status = 'COMPLETED', pending_content_ids = '{}',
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
SELECT id, type, content, creator_id, legacy_shared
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

-- name: SaveCourseDocument :one
-- Optimistic-locked metadata/presentation/preset write + revision bump; no row = stale.
UPDATE courses
SET code = $3,
    title = $4,
    description = $5,
    presentation = $6,
    preset_selection = $7,
    preset_id = $8,
    revision = revision + 1,
    updated_at = now()
WHERE id = $1 AND revision = $2
RETURNING revision;

-- name: UpsertDocumentPage :execrows
-- Upsert a page by its client-supplied id (deferrable unique tolerates reorders).
-- The DO UPDATE's WHERE enforces ownership at the database so a concurrent save of the
-- same id under another course fails (zero rows affected) instead of mutating it.
INSERT INTO pages (id, course_id, title, display_order, presentation, updated_at)
VALUES ($1, $2, $3, $4, $5, now())
ON CONFLICT (id) DO UPDATE
SET title = EXCLUDED.title,
    display_order = EXCLUDED.display_order,
    presentation = EXCLUDED.presentation,
    updated_at = now()
WHERE pages.course_id = EXCLUDED.course_id;

-- name: DeleteDocumentPagesNotIn :exec
-- Removes the course's pages omitted from the new snapshot (cascades their blocks).
DELETE FROM pages
WHERE course_id = $1 AND id <> ALL($2::uuid[]);

-- name: UpsertDocumentBlock :execrows
-- INSERT path: WHERE EXISTS blocks a NEW block from pointing at a page in another course.
-- DO UPDATE path: WHERE EXISTS blocks moving an EXISTING block whose current page is in
-- another course. Same-course moves between pages stay legal (checked via current page_id).
INSERT INTO page_blocks (id, page_id, content_id, question_id, display_order, required, updated_at)
SELECT sqlc.arg(id)::uuid,
       sqlc.arg(page_id)::uuid,
       sqlc.narg(content_id)::uuid,
       sqlc.narg(question_id)::uuid,
       sqlc.arg(display_order)::int,
       sqlc.arg(required)::bool,
       now()
WHERE EXISTS (
    SELECT 1 FROM pages
    WHERE pages.id = sqlc.arg(page_id) AND pages.course_id = sqlc.arg(course_id)
)
ON CONFLICT (id) DO UPDATE
SET page_id = EXCLUDED.page_id,
    content_id = EXCLUDED.content_id,
    question_id = EXCLUDED.question_id,
    display_order = EXCLUDED.display_order,
    required = EXCLUDED.required,
    updated_at = now()
WHERE EXISTS (
    SELECT 1 FROM pages
    WHERE pages.id = page_blocks.page_id AND pages.course_id = sqlc.arg(course_id)
);

-- name: DeleteDocumentBlocksNotIn :exec
-- Removes blocks omitted from the new snapshot across all of the course's pages.
DELETE FROM page_blocks
WHERE page_id IN (SELECT id FROM pages WHERE course_id = $1)
  AND id <> ALL($2::uuid[]);

-- name: CountContentsByIDsAndType :one
-- Existence + type guard for referenced TEXT/MEDIA resources.
SELECT count(*) FROM contents c
WHERE c.id = ANY(sqlc.arg(ids)::uuid[]) AND c.type = sqlc.arg(kind)
AND NOT EXISTS (SELECT 1 FROM media_resource_lifecycle l WHERE l.content_id = c.id AND l.retired_at IS NOT NULL)
AND (c.legacy_shared OR c.creator_id = (SELECT actor_id FROM idempotency_records r WHERE r.id = sqlc.arg(record_id))
    OR EXISTS (SELECT 1 FROM page_blocks b WHERE b.content_id = c.id)
    OR EXISTS (SELECT 1 FROM page_context_texts t WHERE t.text_content_id = c.id));

-- name: DeleteIdempotencyRecord :exec
-- Releases an in-progress claim when the owning request fails, so a retry can reclaim it.
-- Conditional on IN_PROGRESS so a commit the client could not acknowledge keeps its COMPLETED replay.
DELETE FROM idempotency_records WHERE id = $1 AND status = 'IN_PROGRESS';

-- name: InsertCopiedCourse :exec
-- Creates the copy as a fresh unlocked DRAFT at revision 1. A duplicate code
-- (case-insensitive unique index) surfaces as a unique violation.
INSERT INTO courses (id, code, title, description, status, revision, presentation, preset_selection, preset_id)
VALUES ($1, $2, $3, $4, 'DRAFT', 1, $5, $6, $7);

-- name: InsertCopiedQuestion :exec
INSERT INTO questions (id, content, type) VALUES ($1, $2, $3);

-- name: InsertCopiedOption :exec
INSERT INTO options (id, question_id, content, label) VALUES ($1, $2, $3, $4);

-- name: CountCorrectAnswersByQuestionIDs :one
-- Non-zero means the source had graded answers, which the copy deliberately drops.
SELECT count(*) FROM correct_answers WHERE question_id = ANY($1::uuid[]);

-- name: ListCoursePageIDs :many
SELECT id FROM pages WHERE course_id = $1;

-- name: ListCourseBlockIDs :many
SELECT b.id FROM page_blocks b
JOIN pages p ON p.id = b.page_id
WHERE p.course_id = $1;

-- name: CountRetiredIDsInSet :one
-- How many of the given ids are already retired for this course (reuse guard).
SELECT count(*) FROM course_retired_ids
WHERE course_id = $1 AND retired_id = ANY($2::uuid[]);

-- name: CountForeignPageIDs :one
-- How many incoming page ids already belong to a different course (cross-course reuse guard).
SELECT count(*) FROM pages
WHERE course_id <> $1 AND id = ANY($2::uuid[]);

-- name: CountForeignBlockIDs :one
-- How many incoming block ids already live under a different course's page.
SELECT count(*) FROM page_blocks b
JOIN pages p ON p.id = b.page_id
WHERE p.course_id <> $1 AND b.id = ANY($2::uuid[]);

-- name: RecordRetiredIDs :exec
-- Marks ids removed by a save as retired so they cannot be reused later.
INSERT INTO course_retired_ids (course_id, retired_id)
SELECT $1, unnest($2::uuid[])
ON CONFLICT DO NOTHING;

-- name: SetCourseStatus :one
-- Optimistic-locked status transition + revision bump; no row = stale revision.
UPDATE courses
SET status = $3,
    revision = revision + 1,
    updated_at = now()
WHERE id = $1 AND revision = $2
RETURNING revision;

-- name: DocumentUsage :one
SELECT usage_state FROM course_resource_state WHERE course_id = $1;

-- name: DocumentImages :many
SELECT * FROM material_images WHERE content_id = ANY($1::uuid[]);

-- name: LockDocumentContents :many
-- Lock incoming and removed resources together, before any page triggers run.
SELECT c.id FROM contents c
WHERE c.id = ANY(sqlc.arg(ids)::uuid[]) OR c.id IN (
    SELECT b.content_id FROM page_blocks b JOIN pages p ON p.id = b.page_id WHERE p.course_id = sqlc.arg(course_id)
    UNION ALL
    SELECT t.text_content_id FROM page_context_texts t JOIN pages p ON p.id = t.page_id WHERE p.course_id = sqlc.arg(course_id)
) ORDER BY c.id FOR UPDATE;

-- name: LockDocumentQuestions :many
SELECT id, type FROM questions WHERE id = ANY($1::uuid[]) ORDER BY id FOR UPDATE;
