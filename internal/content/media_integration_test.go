//go:build integration

package content

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"sciedu-backend/internal/auth"
	"sciedu-backend/internal/resourcecreate"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestStalledUploadsLeaveQueryPoolAvailablePostgres(t *testing.T) {
	dsn := os.Getenv("RESOURCE_VISIBILITY_INTEGRATION_DATABASE_URL")
	if dsn == "" {
		t.Skip("use a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.MaxConns, cfg.MinConns, cfg.MinIdleConns = 2, 0, 0
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer pool.Close()
	mediaPool, err := pgxpool.NewWithConfig(ctx, cfg.Copy())
	require.NoError(t, err)
	defer mediaPool.Close()
	actor := uuid.New()
	_, err = pool.Exec(ctx, "INSERT INTO users(id,email,name,roles) VALUES($1,$2,'upload pool test',ARRAY['ADMIN']::user_role[])", actor, actor.String()+"@example.test")
	require.NoError(t, err)
	root := t.TempDir()
	svc := NewService(New(pool), nil)
	h := NewHandler(svc, nil)
	runner := resourcecreate.NewRunner(mediaPool)
	h.createMedia = func(ctx context.Context, scope resourcecreate.Scope, load mediaInput) (resourcecreate.Response, error) {
		return svc.runMediaCreation(ctx, runner, scope, root, load)
	}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, nil, auth.NewAuthorizer(contentRoleQuerier{auth.ADMIN}, nil))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(auth.ContextWithUserID(r.Context(), actor)))
	}))
	defer server.Close()
	type outcome struct {
		code int
		err  error
	}
	results := make(chan outcome, 2)
	var writers []*io.PipeWriter
	var forms []*multipart.Writer
	for range 2 {
		reader, writer := io.Pipe()
		writers = append(writers, writer)
		defer writer.Close()
		form := multipart.NewWriter(writer)
		forms = append(forms, form)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/content/media", reader)
		require.NoError(t, err)
		req.Header.Set("Content-Type", form.FormDataContentType())
		req.Header.Set("Idempotency-Key", uuid.NewString())
		go func() {
			res, err := server.Client().Do(req)
			if err != nil {
				results <- outcome{err: err}
				return
			}
			defer res.Body.Close()
			_, err = io.Copy(io.Discard, res.Body)
			results <- outcome{code: res.StatusCode, err: err}
		}()
		part, err := form.CreateFormFile("content", "fixture.bin")
		require.NoError(t, err)
		_, err = part.Write([]byte("pending"))
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool { return mediaPool.Stat().AcquiredConns() == 2 }, time.Second, 10*time.Millisecond)
	queryCtx, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	var result int
	require.NoError(t, pool.QueryRow(queryCtx, "SELECT 1").Scan(&result))
	require.Equal(t, 1, result)
	for i, form := range forms {
		require.NoError(t, form.Close())
		require.NoError(t, writers[i].Close())
	}
	for range 2 {
		select {
		case got := <-results:
			require.NoError(t, got.err)
			require.Equal(t, http.StatusCreated, got.code)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestUploadPoolAcquisitionTimeoutPostgres(t *testing.T) {
	dsn := os.Getenv("RESOURCE_VISIBILITY_INTEGRATION_DATABASE_URL")
	if dsn == "" {
		t.Skip("use a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.MaxConns, cfg.MinConns, cfg.MinIdleConns = 1, 0, 0
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer pool.Close()
	actor := uuid.New()
	_, err = pool.Exec(ctx, "INSERT INTO users(id,email,name,roles) VALUES($1,$2,'pool timeout',ARRAY['ADMIN']::user_role[])", actor, actor.String()+"@example.test")
	require.NoError(t, err)
	held, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer func() {
		if held != nil {
			held.Release()
		}
	}()
	h := NewHandler(NewService(New(pool), nil), nil)
	root := t.TempDir()
	runner := resourcecreate.NewUploadRunner(pool)
	h.createMedia = func(ctx context.Context, scope resourcecreate.Scope, load mediaInput) (resourcecreate.Response, error) {
		return NewService(nil, nil).runMediaCreation(ctx, runner, scope, root, load)
	}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, nil, auth.NewAuthorizer(contentRoleQuerier{auth.ADMIN}, nil))
	key := uuid.NewString()
	data := materialPNG(t)
	call := func() *httptest.ResponseRecorder {
		req := mediaRequest(t, data, materialImagePurpose, key)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req.WithContext(auth.ContextWithUserID(ctx, actor)))
		return rec
	}
	start := time.Now()
	res := call()
	require.Equal(t, http.StatusInternalServerError, res.Code, res.Body.String())
	require.Contains(t, res.Body.String(), "https://developer.mozilla.org/en-US/docs/Web/HTTP/Status/500")
	require.Less(t, time.Since(start), 5*time.Second)
	require.Empty(t, mediaUploadSlots)
	require.NoDirExists(t, filepath.Join(root, uploadDirectory))
	held.Release()
	held = nil
	res = call()
	require.Equal(t, http.StatusCreated, res.Code, res.Body.String())
	require.Empty(t, mediaUploadSlots)
}

func TestMaterialMediaPostgres(t *testing.T) {
	dsn := os.Getenv("RESOURCE_VISIBILITY_INTEGRATION_DATABASE_URL")
	if dsn == "" {
		t.Skip("set RESOURCE_VISIBILITY_INTEGRATION_DATABASE_URL to a disposable database migrated through material images")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	defer pool.Close()

	q := New(pool)
	service := NewService(q, nil)
	runner := resourcecreate.NewRunner(pool)
	scope := resourcecreate.Scope{Actor: uuid.New(), Method: http.MethodPost, Path: "/api/content/media", Key: uuid.New()}
	data := materialPNG(t)
	dir := t.TempDir()
	upload := func() (resourcecreate.Response, error) {
		return service.runMediaCreation(ctx, runner, scope, dir, func(string, func() error) (MediaUploadRequest, string, error) {
			return MediaUploadRequest{Content: bytes.NewReader(data), Filename: "wrong.svg"}, materialImagePurpose, nil
		})
	}

	// Stop the insert at PostgreSQL so we can observe the published file
	// before the missing creator triggers the ownership FK violation.
	blocker, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback(context.Background()) }()
	_, err = blocker.Exec(ctx, "LOCK TABLE contents IN SHARE MODE")
	require.NoError(t, err)
	failure := make(chan error, 1)
	go func() { _, err := upload(); failure <- err }()
	require.Eventually(t, func() bool {
		published := false
		_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && !entry.IsDir() && filepath.Ext(path) == ".png" {
				stored, err := os.ReadFile(path)
				published = err == nil && bytes.Equal(stored, data)
			}
			return nil
		})
		return published
	}, 5*time.Second, 20*time.Millisecond)
	require.NoError(t, blocker.Rollback(ctx))
	select {
	case err = <-failure:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked upload did not complete")
	}
	var dbErr *pgconn.PgError
	require.ErrorAs(t, err, &dbErr)
	require.Equal(t, "23503", dbErr.Code)
	require.Equal(t, "contents_creator_id_fkey", dbErr.ConstraintName)
	files, err := os.ReadDir(filepath.Join(dir, uploadDirectory))
	require.NoError(t, err)
	require.Empty(t, files)

	_, err = pool.Exec(ctx, "INSERT INTO users (id, email, name, roles) VALUES ($1, $2, 'media test', ARRAY['ADMIN']::user_role[])", scope.Actor, scope.Actor.String()+"@example.test")
	require.NoError(t, err)
	first, err := upload()
	require.NoError(t, err)
	require.Equal(t, int32(http.StatusCreated), first.Status)
	replay, err := upload()
	require.NoError(t, err)
	require.Equal(t, first, replay)
	var result materialImageResponse
	require.NoError(t, json.Unmarshal(first.Body, &result))
	item, err := q.GetMediaContent(ctx, result.ID)
	require.NoError(t, err)
	require.Equal(t, scope.Actor, uuid.UUID(item.CreatorID.Bytes))
	metadata, err := q.GetMaterialImage(ctx, result.ID)
	require.NoError(t, err)
	require.Equal(t, result.MIMEType, metadata.MimeType)
	require.Equal(t, result.SHA256, metadata.Sha256)
	require.Equal(t, result.SizeBytes, metadata.SizeBytes)
	stored, err := os.ReadFile(item.Content)
	require.NoError(t, err)
	require.Equal(t, data, stored)
	files, err = os.ReadDir(filepath.Join(dir, uploadDirectory))
	require.NoError(t, err)
	require.Len(t, files, 1)

	_, err = pool.Exec(ctx, "UPDATE resource_creation_replays SET expires_at = now()-interval '1 hour' WHERE actor_id=$1 AND idempotency_key=$2", scope.Actor, scope.Key)
	require.NoError(t, err)
	expiredReplay, err := upload()
	require.NoError(t, err)
	require.Equal(t, first, expiredReplay)
	_, err = service.runMediaCreation(ctx, runner, scope, dir, func(string, func() error) (MediaUploadRequest, string, error) {
		return MediaUploadRequest{Content: bytes.NewReader(append(bytes.Clone(data), 0)), Filename: "wrong.svg"}, materialImagePurpose, nil
	})
	require.Equal(t, http.StatusConflict, resourcecreate.Problem(err).Status)
	require.Equal(t, "urn:sciedu:problem:IDEMPOTENCY_KEY_REUSED", resourcecreate.Problem(err).Type)
	var mediaCount int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM contents WHERE creator_id=$1 AND type='MEDIA'", scope.Actor).Scan(&mediaCount))
	require.Equal(t, 1, mediaCount)
	files, err = os.ReadDir(filepath.Join(dir, uploadDirectory))
	require.NoError(t, err)
	require.Len(t, files, 1)

	roles := contentRoleQuerier{auth.ADMIN}
	h := NewHandler(service, nil).WithVisibility(NewVisibleResources(q, auth.ResourceVisibility{Roles: roles}, nil))
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, nil, auth.NewAuthorizer(roles, nil))
	req := httptest.NewRequest(http.MethodGet, result.URL, nil)
	req = req.WithContext(auth.ContextWithUserID(req.Context(), scope.Actor))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, data, rec.Body.Bytes())
	require.Equal(t, "image/png", rec.Header().Get("Content-Type"))
	require.Equal(t, strconv.Itoa(len(data)), rec.Header().Get("Content-Length"))
	require.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	disposition, _, err := mime.ParseMediaType(rec.Header().Get("Content-Disposition"))
	require.NoError(t, err)
	require.Equal(t, "inline", disposition)

	// Simulate a lost commit response by removing only the application marker.
	// PostgreSQL still has the committed row and replay.
	committedDir := filepath.Dir(item.Content)
	require.NoError(t, os.Remove(filepath.Join(committedDir, committedUploadMarker)))
	now := time.Now()
	old := now.Add(-abandonedUploadAge - time.Hour)
	require.NoError(t, os.Chtimes(committedDir, old, old))
	makeInterrupted := func() (uuid.UUID, string) {
		t.Helper()
		id := uuid.New()
		path := filepath.Join(dir, uploadDirectory, id.String())
		require.NoError(t, os.Mkdir(path, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(path, "incoming"), []byte("partial"), 0o600))
		require.NoError(t, os.Chtimes(path, old, old))
		return id, path
	}
	_, abandonedDir := makeInterrupted()
	activeID, activeDir := makeInterrupted()
	active, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = active.Rollback(context.Background()) }()
	locked, err := lockUploadDirectory(ctx, active, activeID)
	require.NoError(t, err)
	require.True(t, locked)
	require.NoError(t, recoverUploads(ctx, pool, dir, now, service.logger))
	require.NoDirExists(t, abandonedDir)
	require.DirExists(t, activeDir)
	require.FileExists(t, item.Content)
	require.FileExists(t, filepath.Join(committedDir, committedUploadMarker))
	require.NoError(t, active.Rollback(ctx))
	// Exercise both stored path forms against real PostgreSQL. The first scan
	// found the absolute path; the second must find the same file relative to
	// the working directory.
	t.Chdir(filepath.Dir(dir))
	relativeRoot := filepath.Base(dir)
	relativePath, err := filepath.Rel(filepath.Dir(dir), item.Content)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "UPDATE contents SET content=$2 WHERE id=$1", item.ID, toStoredPath(relativePath))
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(committedDir, committedUploadMarker)))
	require.NoError(t, os.Chtimes(committedDir, old, old))
	require.NoError(t, recoverUploads(ctx, pool, relativeRoot, now, service.logger))
	require.NoDirExists(t, activeDir)
	require.FileExists(t, item.Content)
	require.FileExists(t, filepath.Join(committedDir, committedUploadMarker))
	replay, err = upload()
	require.NoError(t, err)
	require.Equal(t, first, replay)
}
