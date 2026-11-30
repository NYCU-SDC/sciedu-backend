//go:build integration

package materials

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedCopySource builds a native v2 source course (via save) that copy can clone.
func seedCopySource(t *testing.T, pool *pgxpool.Pool) (saveFixture, *Service) {
	t.Helper()
	f := seedSaveFixture(t, pool)
	service := NewService(NewStore(pool), nil)
	_, err := service.SaveDocument(t.Context(), f.saveInput(t, f.body(1), uuid.New()))
	require.NoError(t, err, "seed source via save")
	return f, service
}

func copyInput(t *testing.T, f saveFixture, actorID uuid.UUID, code string, key uuid.UUID) (CopyInput, string) {
	t.Helper()
	raw := `{"expectedSourceRevision":2,"code":"` + code + `","title":"Copied"}`
	var req copyRequest
	require.NoError(t, json.Unmarshal([]byte(raw), &req))
	return CopyInput{
		SourceID:       f.courseID,
		ActorID:        actorID,
		Method:         "POST",
		Path:           "/api/courses/" + f.courseID.String() + "/copies",
		IdempotencyKey: key,
		RawBody:        []byte(raw),
		Request:        req,
	}, raw
}

func TestServiceCopyDocument(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	f, service := seedCopySource(t, pool)
	code := "copy-" + uuid.NewString()[:8]

	in, _ := copyInput(t, f, f.actorID, code, uuid.New())
	res, err := service.CopyDocument(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, 201, res.Status)

	var copied EditorDocument
	require.NoError(t, json.Unmarshal(res.Body, &copied))

	t.Cleanup(func() {
		c := context.Background()
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM page_blocks WHERE page_id IN (SELECT id FROM pages WHERE course_id = $1)", copied.ID)
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM pages WHERE course_id = $1", copied.ID)
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM courses WHERE id = $1", copied.ID)
	})

	// New course, revision reset, DRAFT, editable.
	assert.NotEqual(t, f.courseID, copied.ID)
	assert.Equal(t, int64(1), copied.Revision)
	assert.Equal(t, code, copied.Code)
	assert.True(t, copied.Editable)

	// Pages and blocks exist with fresh ids (different from the source's).
	require.Len(t, copied.Pages, 1)
	require.Len(t, copied.Pages[0].Blocks, 2)
	assert.NotEqual(t, f.pageID, copied.Pages[0].ID)
	for _, b := range copied.Pages[0].Blocks {
		assert.NotEqual(t, f.textBlock, b.ID)
		assert.NotEqual(t, f.qBlock, b.ID)
	}

	// Source is untouched (still revision 2, same ids).
	src, err := service.ReadDocument(t.Context(), f.courseID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), src.Revision)
	assert.Equal(t, f.pageID, src.Pages[0].ID)
}

func TestServiceCopyDocumentStaleRevision(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	f, service := seedCopySource(t, pool)

	raw := `{"expectedSourceRevision":99,"code":"stale-` + uuid.NewString()[:8] + `","title":"X"}`
	var req copyRequest
	require.NoError(t, json.Unmarshal([]byte(raw), &req))
	_, err := service.CopyDocument(t.Context(), CopyInput{
		SourceID: f.courseID, ActorID: f.actorID, Method: "POST",
		Path: "/copies", IdempotencyKey: uuid.New(), RawBody: []byte(raw), Request: req,
	})
	assert.ErrorIs(t, err, ErrRevisionConflict)
}

func TestServiceCopyDocumentCodeConflict(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	f, service := seedCopySource(t, pool)
	code := "dup-" + uuid.NewString()[:8]

	in1, _ := copyInput(t, f, f.actorID, code, uuid.New())
	res, err := service.CopyDocument(t.Context(), in1)
	require.NoError(t, err)
	var copied EditorDocument
	require.NoError(t, json.Unmarshal(res.Body, &copied))
	t.Cleanup(func() {
		c := context.Background()
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM page_blocks WHERE page_id IN (SELECT id FROM pages WHERE course_id = $1)", copied.ID)
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM pages WHERE course_id = $1", copied.ID)
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM courses WHERE id = $1", copied.ID)
	})

	// Same code, different key → code conflict.
	in2, _ := copyInput(t, f, f.actorID, code, uuid.New())
	_, err = service.CopyDocument(t.Context(), in2)
	assert.ErrorIs(t, err, ErrCodeConflict)
}
