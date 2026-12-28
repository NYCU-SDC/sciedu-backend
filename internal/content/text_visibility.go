package content

import (
	"context"

	"sciedu-backend/internal/auth"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ContextTextRelationSQL is a trusted, parameterless SELECT supplied in code
// by the document store. It must return page_id and text_content_id UUIDs.
// Request data must never be interpolated into the relation.
type ContextTextRelationSQL string

const textProjection = "SELECT c.id, c.type, c.content, c.creator_id, c.legacy_shared"

func (v *VisibleResources) WithContextTextRelation(relation ContextTextRelationSQL) *VisibleResources {
	v.contextTexts = relation
	return v
}

// Build one predicate for detail, batch, count and page. Context references
// enter through the same Page and experiment checks as PageBlock references.
func (v *VisibleResources) textPredicate() string {
	references := "SELECT page_id, content_id AS text_content_id FROM page_blocks"
	if v.contextTexts != "" {
		references += " UNION ALL SELECT page_id, text_content_id FROM (" + string(v.contextTexts) + ") context_refs"
	}
	return ` FROM contents c
	WHERE c.type = 'TEXT'
	AND NOT EXISTS (SELECT 1 FROM media_resource_lifecycle l WHERE l.content_id = c.id AND l.retired_at IS NOT NULL)
	AND (($1::boolean AND (c.legacy_shared OR c.creator_id = $2::uuid))
		OR EXISTS (
			SELECT 1 FROM (` + references + `) r
			JOIN pages p ON p.id = r.page_id
			WHERE r.text_content_id = c.id AND ($1::boolean OR EXISTS (
				SELECT 1 FROM courses co
				JOIN experiment_courses ec ON ec.course_id = co.id
				JOIN experiments e ON e.id = ec.experiment_id
				JOIN experiment_participants ep ON ep.experiment_id = e.id
				WHERE co.id = p.course_id AND co.status = 'PUBLISHED'
				AND e.id = $3::uuid AND ep.user_id = $2::uuid AND e.status = 'ACTIVE'
				AND e.scheduled_start_at <= CURRENT_TIMESTAMP AND CURRENT_TIMESTAMP < e.scheduled_end_at
			))
		))`
}

func (v *VisibleResources) selectTexts(ctx context.Context, scope auth.ResourceReadScope, suffix string, args ...any) ([]Content, error) {
	rows, err := v.q.db.Query(ctx, textProjection+v.textPredicate()+suffix, append([]any{scope.Management, scope.Actor, scope.Experiment}, args...)...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Content])
}

func (v *VisibleResources) selectText(ctx context.Context, scope auth.ResourceReadScope, id uuid.UUID) (Content, error) {
	var item Content
	err := v.q.db.QueryRow(ctx, textProjection+v.textPredicate()+" AND c.id = $4", scope.Management, scope.Actor, scope.Experiment, id).
		Scan(&item.ID, &item.Type, &item.Content, &item.CreatorID, &item.LegacyShared)
	return item, err
}
