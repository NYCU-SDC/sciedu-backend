-- name: ListPagesByCourse :many
SELECT id, course_id, title, display_order, presentation, created_at, updated_at
FROM pages
WHERE course_id = $1
ORDER BY display_order;

-- name: GetPageByID :one
SELECT id, course_id, title, display_order, presentation, created_at, updated_at
FROM pages
WHERE id = $1;

-- name: CreatePage :one
INSERT INTO pages (course_id, title, display_order)
VALUES ($1, $2, $3)
RETURNING id, course_id, title, display_order, presentation, created_at, updated_at;

-- name: UpdatePage :one
UPDATE pages
SET title = $2,
    display_order = $3,
    updated_at = NOW()
WHERE id = $1
RETURNING id, course_id, title, display_order, presentation, created_at, updated_at;

-- name: DeletePage :execrows
DELETE FROM pages
WHERE id = $1;

-- name: CourseHasPresentation :one
-- True when the course is a native v2 document (edits must go through the editor).
SELECT (presentation IS NOT NULL)::boolean AS has_presentation FROM courses WHERE id = $1;

-- name: BumpCourseRevision :exec
-- Advances a course's revision so v2 readers observe a legacy mutation.
UPDATE courses SET revision = revision + 1, updated_at = NOW() WHERE id = $1;

-- name: LockCourseForPageReorder :one
-- The foreign key check for a concurrent Page insert takes a key-share lock on
-- this Course row. FOR UPDATE conflicts with that lock and freezes membership
-- until the reorder transaction commits.
SELECT id
FROM courses
WHERE id = $1
FOR UPDATE;

-- name: DeferOrderConstraints :exec
-- Both deferrable constraints in this schema are display-order uniqueness
-- constraints. Defer them until commit so reorder cycles can move directly to
-- their final positions.
SET CONSTRAINTS ALL DEFERRED;

-- name: SetPageOrders :many
-- Array position becomes the new display_order. The unique constraint is
-- deferred by the caller and rechecked when the transaction commits.
UPDATE pages
SET display_order = data.ord - 1,
    updated_at = NOW()
FROM unnest(sqlc.arg(page_ids)::uuid[]) WITH ORDINALITY AS data(id, ord)
WHERE pages.id = data.id
  AND pages.course_id = sqlc.arg(course_id)
RETURNING pages.id, pages.course_id, pages.title, pages.display_order, pages.presentation, pages.created_at, pages.updated_at;

-- name: LegacyCourseEditable :one
-- The caller already holds the course lock. Missing history is not proof of editability.
SELECT EXISTS (SELECT 1 FROM course_resource_state WHERE course_id = $1 AND usage_state = 'NEVER_USED');
