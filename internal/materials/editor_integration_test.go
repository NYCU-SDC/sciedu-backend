//go:build integration

package materials

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type editorFixture struct {
	courseID   uuid.UUID
	pageID     uuid.UUID
	textID     uuid.UUID
	questionID uuid.UUID
}

func seedEditorFixture(t *testing.T, pool *pgxpool.Pool) editorFixture {
	t.Helper()
	ctx := t.Context()
	suffix := uuid.NewString()
	var f editorFixture

	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO courses (code, title, presentation)
		 VALUES ($1, $2, '{"version":2,"profile":"general","navigation":"stepper","chatAppearance":null}'::jsonb)
		 RETURNING id`,
		"editor-"+suffix, "Editor Course").Scan(&f.courseID), "seed course")

	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO pages (course_id, title, display_order, presentation)
		 VALUES ($1, $2, 0, '{"version":2,"contextTextIds":[]}'::jsonb)
		 RETURNING id`,
		f.courseID, "Page 1").Scan(&f.pageID), "seed page")

	require.NoError(t, pool.QueryRow(ctx,
		"INSERT INTO contents (type, content) VALUES ('TEXT', $1) RETURNING id",
		"hello body").Scan(&f.textID), "seed content")

	require.NoError(t, pool.QueryRow(ctx,
		"INSERT INTO questions (content, type) VALUES ($1, 'CHOICE') RETURNING id",
		"pick one").Scan(&f.questionID), "seed question")
	_, err := pool.Exec(ctx,
		"INSERT INTO options (question_id, content, label) VALUES ($1, 'A', 'a'), ($1, 'B', 'b')",
		f.questionID)
	require.NoError(t, err, "seed options")

	_, err = pool.Exec(ctx,
		"INSERT INTO page_blocks (page_id, content_id, display_order, required) VALUES ($1, $2, 0, false)",
		f.pageID, f.textID)
	require.NoError(t, err, "seed text block")
	_, err = pool.Exec(ctx,
		"INSERT INTO page_blocks (page_id, question_id, display_order, required) VALUES ($1, $2, 1, true)",
		f.pageID, f.questionID)
	require.NoError(t, err, "seed question block")

	t.Cleanup(func() {
		c := context.Background()
		//nolint:errcheck // best-effort cleanup
		pool.Exec(c, "DELETE FROM page_blocks WHERE page_id = $1", f.pageID)
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM options WHERE question_id = $1", f.questionID)
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM questions WHERE id = $1", f.questionID)
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM pages WHERE id = $1", f.pageID)
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM courses WHERE id = $1", f.courseID)
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM contents WHERE id = $1", f.textID)
	})
	return f
}

func TestServiceReadDocumentAssemblesNativeV2(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	f := seedEditorFixture(t, pool)
	service := NewService(NewStore(pool), nil)

	doc, err := service.ReadDocument(t.Context(), f.courseID)
	require.NoError(t, err)

	assert.Equal(t, 2, doc.SchemaVersion)
	assert.Equal(t, f.courseID, doc.ID)
	assert.Equal(t, int64(1), doc.Revision)
	require.Len(t, doc.Pages, 1)
	require.Len(t, doc.Pages[0].Blocks, 2)
	assert.Equal(t, "TEXT", doc.Pages[0].Blocks[0].Type)
	assert.Equal(t, "QUESTION", doc.Pages[0].Blocks[1].Type)
	assert.Len(t, doc.Resources.Texts, 1)
	require.Len(t, doc.Resources.Questions, 1)
	assert.Len(t, doc.Resources.Questions[0].Options, 2)
}

func TestServiceReadDocumentMissingCourseReturnsNotFound(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	service := NewService(NewStore(pool), nil)

	_, err := service.ReadDocument(t.Context(), uuid.New())
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestServiceReadDocumentEmptyDraftProjection(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	service := NewService(NewStore(pool), nil)

	var legacyID uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(),
		"INSERT INTO courses (code, title) VALUES ($1, $2) RETURNING id",
		"legacy-"+uuid.NewString(), "Legacy").Scan(&legacyID))
	t.Cleanup(func() {
		//nolint:errcheck
		pool.Exec(context.Background(), "DELETE FROM courses WHERE id = $1", legacyID)
	})

	doc, err := service.ReadDocument(t.Context(), legacyID)
	require.NoError(t, err)
	assert.Empty(t, doc.Pages)
	assert.Contains(t, string(doc.Presentation), "general")
}
