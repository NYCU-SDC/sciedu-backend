package content

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestContextTextRelationSharesVisibilityPredicate(t *testing.T) {
	v := &VisibleResources{}
	baseline := v.textPredicate()
	require.NotContains(t, baseline, "context_refs")
	const relation = "SELECT page_id, text_content_id FROM fixture_context"
	withContext := v.WithContextTextRelation(relation).textPredicate()
	require.Contains(t, withContext, "UNION ALL SELECT page_id, text_content_id FROM ("+relation+")")
	for _, clause := range []string{
		"c.legacy_shared OR c.creator_id = $2::uuid",
		"r.text_content_id = c.id",
		"p.id = r.page_id",
		"co.status = 'PUBLISHED'",
		"e.id = $3::uuid AND ep.user_id = $2::uuid AND e.status = 'ACTIVE'",
		"CURRENT_TIMESTAMP < e.scheduled_end_at",
		"l.retired_at IS NOT NULL",
	} {
		require.Contains(t, baseline, clause)
		require.Contains(t, withContext, clause)
	}
	require.Equal(t, baseline, v.WithContextTextRelation("").textPredicate())
}
