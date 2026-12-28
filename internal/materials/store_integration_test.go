//go:build integration

package materials

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newMaterialsIntegrationPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	databaseURL := os.Getenv("MATERIALS_INTEGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("MATERIALS_INTEGRATION_DATABASE_URL is not set")
	}

	pool, err := pgxpool.New(t.Context(), databaseURL)
	if err != nil {
		t.Fatalf("create integration pool: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := pool.Ping(t.Context()); err != nil {
		t.Fatalf("reach integration database: %v", err)
	}
	return pool
}

type materialsFixture struct {
	actorID  uuid.UUID
	courseID uuid.UUID
}

func seedMaterialsFixture(t *testing.T, pool *pgxpool.Pool) materialsFixture {
	t.Helper()

	ctx := t.Context()
	suffix := uuid.NewString()
	fixture := materialsFixture{actorID: uuid.New()}

	_, err := pool.Exec(ctx,
		"INSERT INTO users (id, email, name, roles) VALUES ($1, $2, $3, ARRAY['EXPERIMENTER']::user_role[])",
		fixture.actorID, fmt.Sprintf("materials-%s@example.invalid", suffix), "Materials Actor")
	require.NoError(t, err, "seed actor")

	require.NoError(t, pool.QueryRow(ctx,
		"INSERT INTO courses (code, title) VALUES ($1, $2) RETURNING id",
		"materials-"+suffix, "Materials Course").Scan(&fixture.courseID), "seed course")

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		//nolint:errcheck // best-effort cleanup
		pool.Exec(cleanupCtx, "DELETE FROM idempotency_records WHERE actor_id = $1", fixture.actorID)
		//nolint:errcheck
		pool.Exec(cleanupCtx, "DELETE FROM courses WHERE id = $1", fixture.courseID)
		//nolint:errcheck
		pool.Exec(cleanupCtx, "DELETE FROM users WHERE id = $1", fixture.actorID)
	})

	return fixture
}

func TestStoreNewCourseStartsAtRevisionOne(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	fixture := seedMaterialsFixture(t, pool)
	store := NewStore(pool)

	course, err := store.CourseDocumentHeader(t.Context(), fixture.courseID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), course.Revision)
	assert.Equal(t, "UNSELECTED", course.PresetSelection)
	assert.False(t, course.PresetID.Valid)
}

func TestStoreCourseDocumentHeaderMissingReturnsNotFound(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	seedMaterialsFixture(t, pool)
	store := NewStore(pool)

	_, err := store.CourseDocumentHeader(t.Context(), uuid.New())
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestStoreBumpCourseRevisionAdvancesOnMatch(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	fixture := seedMaterialsFixture(t, pool)
	store := NewStore(pool)

	next, err := store.BumpCourseRevision(t.Context(), fixture.courseID, 1)
	require.NoError(t, err)
	assert.Equal(t, int64(2), next)

	header, err := store.CourseDocumentHeader(t.Context(), fixture.courseID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), header.Revision)
}

func TestStoreBumpCourseRevisionConflictsOnStale(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	fixture := seedMaterialsFixture(t, pool)
	store := NewStore(pool)

	// First writer advances 1 -> 2.
	_, err := store.BumpCourseRevision(t.Context(), fixture.courseID, 1)
	require.NoError(t, err)

	// Second writer still believes revision is 1.
	_, err = store.BumpCourseRevision(t.Context(), fixture.courseID, 1)
	assert.ErrorIs(t, err, ErrRevisionConflict)
}

func TestStoreClaimIdempotencyKey(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	fixture := seedMaterialsFixture(t, pool)
	store := NewStore(pool)

	key := uuid.New()
	params := InsertIdempotencyRecordParams{
		ActorID:            fixture.actorID,
		Method:             "PUT",
		Path:               fmt.Sprintf("/api/courses/%s/editor", fixture.courseID),
		IdempotencyKey:     key,
		RequestFingerprint: "fp-1",
	}

	first, claimed, err := store.ClaimIdempotencyKey(t.Context(), params)
	require.NoError(t, err)
	assert.True(t, claimed, "first claim should own the key")
	assert.Equal(t, "IN_PROGRESS", first.Status)

	// Same scope + key returns the existing record without claiming.
	again, claimed, err := store.ClaimIdempotencyKey(t.Context(), params)
	require.NoError(t, err)
	assert.False(t, claimed, "duplicate claim should not own the key")
	assert.Equal(t, first.ID, again.ID)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, store.ReleaseIdempotencyKey(canceled, first.ID))
	retry, claimed, err := store.ClaimIdempotencyKey(t.Context(), params)
	require.NoError(t, err)
	require.True(t, claimed)
	require.NotEqual(t, first.ID, retry.ID)
}

func TestStoreCompleteIdempotencyRecordStoresResponse(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	fixture := seedMaterialsFixture(t, pool)
	store := NewStore(pool)

	key := uuid.New()
	params := InsertIdempotencyRecordParams{
		ActorID:            fixture.actorID,
		Method:             "POST",
		Path:               fmt.Sprintf("/api/courses/%s/copies", fixture.courseID),
		IdempotencyKey:     key,
		RequestFingerprint: "fp-2",
	}

	record, claimed, err := store.ClaimIdempotencyKey(t.Context(), params)
	require.NoError(t, err)
	require.True(t, claimed)

	body := []byte(`{"id":"new-course"}`)
	require.NoError(t, store.CompleteIdempotencyRecord(t.Context(), record.ID, 201, body))

	// A lost commit acknowledgement may trigger cleanup after success.
	require.NoError(t, store.ReleaseIdempotencyKey(t.Context(), record.ID))
	stored, claimed, err := store.ClaimIdempotencyKey(t.Context(), params)
	require.False(t, claimed)
	require.NoError(t, err)
	assert.Equal(t, "COMPLETED", stored.Status)
	assert.True(t, stored.ResponseStatus.Valid)
	assert.Equal(t, int32(201), stored.ResponseStatus.Int32)
	assert.JSONEq(t, string(body), string(stored.ResponseBody))
}
