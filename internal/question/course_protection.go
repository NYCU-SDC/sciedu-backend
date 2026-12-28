package question

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// LockQuestionCourses must run before locking the question. Document and
// attachment writers must use the same Course-first order.
func (q *Queries) LockQuestionCourses(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error) {
	rows, err := q.db.Query(ctx, `
		SELECT c.id FROM courses c
		WHERE EXISTS (SELECT 1 FROM pages p JOIN page_blocks b ON b.page_id = p.id
			WHERE p.course_id = c.id AND b.question_id = $1)
		ORDER BY c.id FOR UPDATE OF c`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// ReviseQuestionCourses rechecks references in a fresh statement after the
// question lock. A newly attached course cannot be written without its lock.
func (q *Queries) ReviseQuestionCourses(ctx context.Context, id uuid.UUID, locked []uuid.UUID) error {
	if locked == nil {
		locked = []uuid.UUID{}
	}
	var blocked, protected bool
	err := q.db.QueryRow(ctx, `
		SELECT COALESCE(bool_or(
			NOT (p.course_id = ANY($2::uuid[]))
			OR c.presentation IS NOT NULL
			OR s.schema_version IS DISTINCT FROM 1
			OR s.usage_state IS DISTINCT FROM 'NEVER_USED'
		), false), COALESCE(bool_or(s.usage_state IN ('USED', 'UNKNOWN')), false)
			FROM pages p JOIN page_blocks b ON b.page_id = p.id
			JOIN courses c ON c.id = p.course_id
			LEFT JOIN course_resource_state s ON s.course_id = p.course_id
			WHERE b.question_id = $1`, id, locked).Scan(&blocked, &protected)
	if err != nil {
		return err
	}
	if protected {
		return fmt.Errorf("%w: %w", errQuestionUpdateReferenced, errQuestionProtectedCourse)
	}
	if blocked {
		return errQuestionUpdateReferenced
	}
	if len(locked) == 0 {
		return nil
	}
	_, err = q.db.Exec(ctx, `
		UPDATE courses s SET revision = revision + 1, updated_at = now()
		WHERE s.id = ANY($2::uuid[]) AND EXISTS (
			SELECT 1 FROM pages p JOIN page_blocks b ON b.page_id = p.id
			WHERE p.course_id = s.id AND b.question_id = $1
		)`, id, locked)
	return err
}
