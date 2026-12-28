//go:build integration

package materials

import (
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedPublishable saves a publishable native v2 course (leaving it at revision 2).
func seedPublishable(t *testing.T, pool *pgxpool.Pool) (saveFixture, *Service) {
	t.Helper()
	f := seedSaveFixture(t, pool)
	service := NewService(NewStore(pool), nil)
	_, err := service.SaveDocument(t.Context(), f.saveInput(t, f.body(1), uuid.New()))
	require.NoError(t, err)
	return f, service
}

func statusInput(f saveFixture, target string, expectedRevision int64, key uuid.UUID) (SetStatusInput, []byte) {
	raw := []byte(`{"status":"` + target + `","expectedRevision":` + strconv.FormatInt(expectedRevision, 10) + `}`)
	return SetStatusInput{
		CourseID:         f.courseID,
		ActorID:          f.actorID,
		Method:           "PUT",
		Path:             "/api/courses/" + f.courseID.String() + "/status",
		IdempotencyKey:   key,
		TargetStatus:     target,
		ExpectedRevision: expectedRevision,
		RawBody:          raw,
	}, raw
}

func TestServiceSetStatusPublish(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	f, service := seedPublishable(t, pool)
	key := uuid.New()

	in, _ := statusInput(f, "PUBLISHED", 2, key)
	res, err := service.SetStatus(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, 200, res.Status)

	doc, err := service.ReadDocument(t.Context(), f.courseID)
	require.NoError(t, err)
	assert.Equal(t, "PUBLISHED", doc.Status)
	assert.Equal(t, int64(3), doc.Revision)

	// Same key replays the original body even though revision moved.
	replay, err := service.SetStatus(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, res.Body, replay.Body)
}

func TestServiceSetStatusRevisionConflict(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	f, service := seedPublishable(t, pool)

	in, _ := statusInput(f, "PUBLISHED", 99, uuid.New())
	_, err := service.SetStatus(t.Context(), in)
	assert.ErrorIs(t, err, ErrRevisionConflict)
}

func TestServiceSetStatusArchiveSkipsPublishChecks(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	f, service := seedPublishable(t, pool)

	in, _ := statusInput(f, "ARCHIVED", 2, uuid.New())
	res, err := service.SetStatus(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, 200, res.Status)

	doc, err := service.ReadDocument(t.Context(), f.courseID)
	require.NoError(t, err)
	assert.Equal(t, "ARCHIVED", doc.Status)
	assert.Equal(t, int64(3), doc.Revision)
}

func TestStoredDocumentValidationIsAtomic(t *testing.T) {
	db := newMaterialsIntegrationPool(t)
	f, svc := seedPublishable(t, db)
	_, err := db.Exec(t.Context(), `UPDATE pages SET presentation=jsonb_set(presentation,'{nodes,0,children,0,blockId}',to_jsonb(gen_random_uuid())) WHERE id=$1`, f.pageID)
	require.NoError(t, err)
	in, _ := statusInput(f, "PUBLISHED", 2, uuid.New())
	_, err = svc.SetStatus(t.Context(), in)
	require.ErrorIs(t, err, ErrInvalidReference)
	cp, _ := copyInput(t, f, f.actorID, "invalid-"+uuid.NewString(), uuid.New())
	_, err = svc.CopyDocument(t.Context(), cp)
	require.ErrorIs(t, err, ErrInvalidReference)
	var unchanged bool
	require.NoError(t, db.QueryRow(t.Context(), `SELECT revision=2 AND status='DRAFT' AND NOT EXISTS(SELECT 1 FROM courses WHERE code=$2) FROM courses WHERE id=$1`, f.courseID, cp.Request.Code).Scan(&unchanged))
	require.True(t, unchanged)
}
