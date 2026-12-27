//go:build integration

package content

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sciedu-backend/internal/auth"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestRejectedContentDeleteLeavesNoLifecycleStatePostgres(t *testing.T) {
	dsn := os.Getenv("RESOURCE_LIFECYCLE_INTEGRATION_DATABASE_URL")
	if dsn == "" {
		t.Skip("use a disposable PostgreSQL database migrated through media lifecycle")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	defer pool.Close()
	q := New(pool)
	path := filepath.Join(t.TempDir(), "image.bin")
	require.NoError(t, os.WriteFile(path, []byte("keep"), 0o600))
	actor := uuid.New()
	_, err = pool.Exec(ctx, "INSERT INTO users(id,email,name,roles) VALUES ($1,$2,'retirement owner',ARRAY['ADMIN']::user_role[])", actor, actor.String()+"@example.test")
	require.NoError(t, err)
	row, err := q.CreateOwnedMediaContent(ctx, CreateOwnedMediaContentParams{
		Content: path, CreatorID: pgtype.UUID{Bytes: actor, Valid: true},
	})
	require.NoError(t, err)

	mux := http.NewServeMux()
	roles := contentRoleQuerier{auth.ADMIN}
	NewHandler(NewService(q, nil), nil).
		WithVisibility(NewVisibleResources(q, auth.ResourceVisibility{Roles: roles}, nil)).
		RegisterRoutes(mux, nil, auth.NewAuthorizer(roles, nil))
	checkRejected := func(id uuid.UUID, detail string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodDelete, "/api/content/"+id.String(), nil)
		req = req.WithContext(auth.ContextWithUserID(req.Context(), actor))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), detail)
		var lifecycleExists bool
		require.NoError(t, pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM media_resource_lifecycle WHERE content_id=$1)", id).Scan(&lifecycleExists))
		require.False(t, lifecycleExists)
		stored, err := q.GetMediaContent(ctx, row.ID)
		require.NoError(t, err)
		require.Equal(t, row, stored)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "keep", string(data))
	}
	text, err := q.CreateTextContent(ctx, "text with unverified context references")
	require.NoError(t, err)
	checkRejected(text.ID, errContentDeletionUnverified.Error())
	checkRejected(text.ID, errContentDeletionUnverified.Error())

	courseID, pageID := uuid.New(), uuid.New()
	_, err = pool.Exec(ctx, "INSERT INTO courses(id,code,title) VALUES ($1,$2,'retention')", courseID, courseID.String())
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "INSERT INTO pages(id,course_id,title,display_order) VALUES ($1,$2,'retention',0)", pageID, courseID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "INSERT INTO page_blocks(page_id,content_id,display_order,required) VALUES ($1,$2,0,false)", pageID, row.ID)
	require.NoError(t, err)
	checkRejected(row.ID, errContentReferenced.Error())

	// Detachment starts the clock. Reattachment clears it, even if an older
	// orphan would otherwise already have passed the retention threshold.
	_, err = pool.Exec(ctx, "DELETE FROM page_blocks WHERE content_id=$1", row.ID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "UPDATE media_resource_lifecycle SET orphaned_at=now()-interval '8 days' WHERE content_id=$1", row.ID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "INSERT INTO page_blocks(page_id,content_id,display_order,required) VALUES ($1,$2,0,false)", pageID, row.ID)
	require.NoError(t, err)
	checkRejected(row.ID, errContentReferenced.Error())
	_, err = pool.Exec(ctx, "DELETE FROM page_blocks WHERE content_id=$1", row.ID)
	require.NoError(t, err)
	var withinRetention bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT orphaned_at > now()-interval '7 days' FROM media_resource_lifecycle WHERE content_id=$1", row.ID).Scan(&withinRetention))
	require.True(t, withinRetention)

	readMedia := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/content/media/"+row.ID.String(), nil)
		req = req.WithContext(auth.ContextWithUserID(req.Context(), actor))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	before := readMedia()
	require.Equal(t, http.StatusOK, before.Code, before.Body.String())
	require.Equal(t, "keep", before.Body.String())
	req := httptest.NewRequest(http.MethodDelete, "/api/content/"+row.ID.String(), nil)
	req = req.WithContext(auth.ContextWithUserID(req.Context(), actor))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	require.Empty(t, rec.Body.String())
	retired, err := q.isMediaRetired(ctx, row.ID)
	require.NoError(t, err)
	require.True(t, retired)
	require.FileExists(t, path)
	require.Equal(t, http.StatusNotFound, readMedia().Code)
	_, err = pool.Exec(ctx, "INSERT INTO page_blocks(page_id,content_id,display_order,required) VALUES ($1,$2,0,false)", pageID, row.ID)
	require.Error(t, err)

	// A retire request waiting for an in-flight attachment must see that
	// reference when the attachment commits.
	raceCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	other, err := q.CreateMediaContent(raceCtx, path)
	require.NoError(t, err)
	attachment, err := pool.Begin(raceCtx)
	require.NoError(t, err)
	defer func() { _ = attachment.Rollback(raceCtx) }()
	var pid int32
	require.NoError(t, attachment.QueryRow(raceCtx, "SELECT pg_backend_pid()").Scan(&pid))
	_, err = attachment.Exec(raceCtx, "INSERT INTO page_blocks(page_id,content_id,display_order,required) VALUES ($1,$2,0,false)", pageID, other.ID)
	require.NoError(t, err)
	result := make(chan error, 1)
	go func() { result <- NewService(q, nil).DeleteContent(raceCtx, other.ID) }()
	require.Eventually(t, func() bool {
		var waiting bool
		err := pool.QueryRow(raceCtx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid))
		)`, pid).Scan(&waiting)
		return err == nil && waiting
	}, 3*time.Second, 20*time.Millisecond)
	require.NoError(t, attachment.Commit(raceCtx))
	select {
	case err := <-result:
		require.ErrorIs(t, err, errContentReferenced)
	case <-raceCtx.Done():
		t.Fatal(raceCtx.Err())
	}
}
