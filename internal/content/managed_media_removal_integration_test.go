//go:build integration

package content

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sciedu-backend/internal/resourcecreate"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestManagedMediaRemovalPostgres(t *testing.T) {
	dsn := os.Getenv("RESOURCE_LIFECYCLE_INTEGRATION_DATABASE_URL")
	if dsn == "" {
		t.Skip("use a disposable PostgreSQL database migrated through 30")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", cfg.ConnConfig.Host)
	require.Regexp(t, "^sciedu147_.*_fresh$", cfg.ConnConfig.Database)
	ctx := t.Context()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer pool.Close()
	t.Chdir(t.TempDir())
	q := New(pool)
	svc := NewService(q, nil)
	runner := resourcecreate.NewRunner(pool)
	actor := uuid.New()
	_, err = pool.Exec(ctx, "INSERT INTO users(id,email,name,roles) VALUES($1,$2,'managed media',ARRAY['ADMIN']::user_role[])", actor, actor.String()+"@example.test")
	require.NoError(t, err)
	data := materialPNG(t)
	upload := func() Content {
		scope := resourcecreate.Scope{Actor: actor, Method: "POST", Path: "/api/content/media", Key: uuid.New()}
		res, err := svc.runMediaCreation(ctx, runner, scope, defaultUploadDir, func(string, func() error) (MediaUploadRequest, string, error) {
			return MediaUploadRequest{Content: bytes.NewReader(data), Filename: "fixture.png"}, materialImagePurpose, nil
		})
		require.NoError(t, err)
		var result materialImageResponse
		require.NoError(t, json.Unmarshal(res.Body, &result))
		item, err := q.GetMediaContent(ctx, result.ID)
		require.NoError(t, err)
		return item
	}
	first, second := upload(), upload()
	require.NotEqual(t, filepath.Dir(first.Content), filepath.Dir(second.Content))
	require.FileExists(t, first.Content)
	require.FileExists(t, second.Content)
	course, page := uuid.New(), uuid.New()
	_, err = pool.Exec(ctx, "INSERT INTO courses(id,code,title) VALUES($1,$2,'managed media')", course, course.String())
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "INSERT INTO pages(id,course_id,title,display_order) VALUES($1,$2,'managed media',0)", page, course)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "INSERT INTO page_blocks(page_id,content_id,display_order,required) VALUES($1,$2,0,false),($1,$2,1,false)", page, first.ID)
	require.NoError(t, err)
	outcome, err := q.CheckContentDeletion(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, "referenced", outcome)
	require.FileExists(t, first.Content)
	_, err = pool.Exec(ctx, "DELETE FROM page_blocks WHERE page_id=$1 AND display_order=0", page)
	require.NoError(t, err)
	outcome, err = q.CheckContentDeletion(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, "referenced", outcome)
	require.FileExists(t, first.Content)
	_, err = pool.Exec(ctx, "DELETE FROM page_blocks WHERE page_id=$1", page)
	require.NoError(t, err)
	outcome, err = q.CheckContentDeletion(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, "retired", outcome)
	withLocked := func(id uuid.UUID, change func(lifecycleResource) lifecycleResource, remove bool) error {
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			store := postgresLifecycleTx{tx: tx}
			r, err := store.lockResource(ctx, id)
			if err != nil {
				return err
			}
			if change != nil {
				r = change(r)
			}
			return store.checkManagedMedia(ctx, r, remove)
		})
	}
	for _, alias := range []string{first.Content, strings.Replace(first.Content, "/.uploads/", "/.uploads/../.uploads/", 1)} {
		claim, err := q.CreateMediaContent(ctx, alias)
		require.NoError(t, err)
		// A retired row still owns its path.
		_, err = pool.Exec(ctx, "INSERT INTO media_resource_lifecycle VALUES($1,now(),now())", claim.ID)
		require.NoError(t, err)
		require.ErrorIs(t, withLocked(first.ID, nil, true), errAmbiguousManagedMedia)
		require.FileExists(t, first.Content)
		_, err = pool.Exec(ctx, "DELETE FROM contents WHERE id=$1", claim.ID)
		require.NoError(t, err)
	}
	require.ErrorIs(t, withLocked(first.ID, func(r lifecycleResource) lifecycleResource { r.legacy = true; return r }, true), errAmbiguousManagedMedia)
	require.ErrorIs(t, withLocked(first.ID, func(r lifecycleResource) lifecycleResource {
		r.path = strings.Replace(r.path, "/.uploads/", "/.uploads/../.uploads/", 1)
		return r
	}, true), errAmbiguousManagedMedia)
	extra := filepath.Join(filepath.Dir(first.Content), "unexpected")
	require.NoError(t, os.WriteFile(extra, []byte("keep"), 0o600))
	require.ErrorIs(t, withLocked(first.ID, nil, true), errAmbiguousManagedMedia)
	require.FileExists(t, extra)
	require.FileExists(t, first.Content)
	require.NoError(t, os.Remove(extra))

	t.Run("symlinks", func(t *testing.T) {
		absolute, err := filepath.Abs(second.Content)
		require.NoError(t, err)
		moved := filepath.Join(t.TempDir(), "saved-first")
		require.NoError(t, os.Rename(first.Content, moved))
		defer func() { require.NoError(t, os.Rename(moved, first.Content)) }()
		if err := os.Symlink(absolute, first.Content); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		defer func() { require.NoError(t, os.Remove(first.Content)) }()
		require.ErrorIs(t, withLocked(first.ID, nil, true), errAmbiguousManagedMedia)
		require.FileExists(t, second.Content)
	})
	t.Run("symlink alias in another row", func(t *testing.T) {
		target, err := filepath.Abs(first.Content)
		require.NoError(t, err)
		alias := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(target, alias); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		claim, err := q.CreateMediaContent(ctx, alias)
		require.NoError(t, err)
		defer func() { _, _ = pool.Exec(ctx, "DELETE FROM contents WHERE id=$1", claim.ID) }()
		require.ErrorIs(t, withLocked(first.ID, nil, true), errAmbiguousManagedMedia)
		require.FileExists(t, first.Content)
	})

	// An actual FK forces database rollback after unlink. Retry can safely
	// recognize the missing owned file while the retirement row survives.
	guard := pgx.Identifier{"managed_guard_" + uuid.NewString()}.Sanitize()
	_, err = pool.Exec(ctx, "CREATE TABLE "+guard+" (id uuid REFERENCES contents(id))")
	require.NoError(t, err)
	defer func() { _, _ = pool.Exec(context.Background(), "DROP TABLE "+guard) }()
	_, err = pool.Exec(ctx, "INSERT INTO "+guard+" VALUES($1)", first.ID)
	require.NoError(t, err)
	removeThenDelete := func() error {
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			store := postgresLifecycleTx{tx: tx}
			r, err := store.lockResource(ctx, first.ID)
			if err != nil {
				return err
			}
			if err = store.checkManagedMedia(ctx, r, true); err != nil {
				return err
			}
			return store.deleteResource(ctx, first.ID)
		})
	}
	require.Error(t, removeThenDelete())
	require.NoFileExists(t, first.Content)
	require.FileExists(t, second.Content)
	require.NoError(t, withLocked(first.ID, nil, true))
	_, err = pool.Exec(ctx, "DELETE FROM "+guard+" WHERE id=$1", first.ID)
	require.NoError(t, err)
	require.NoError(t, removeThenDelete())
	remaining, err := os.ReadFile(second.Content)
	require.NoError(t, err)
	require.Equal(t, data, remaining)

	// Use the actual collector path with a known-empty operation relation in
	// this isolated test. Production has no authoritative dependency wired.
	third := upload()
	opTable := pgx.Identifier{"managed_ops_" + uuid.NewString()}.Sanitize()
	_, err = pool.Exec(ctx, "CREATE TABLE "+opTable+" (id uuid, kind text)")
	require.NoError(t, err)
	defer func() { _, _ = pool.Exec(context.Background(), "DROP TABLE "+opTable) }()
	now := time.Now().UTC().Truncate(time.Microsecond)
	cutoff := now.Add(-orphanRetention)
	_, err = pool.Exec(ctx, "INSERT INTO media_resource_lifecycle(content_id,orphaned_at) VALUES($1,$2)", third.ID, cutoff)
	require.NoError(t, err)
	lifecycle := NewResourceLifecycle(pool, q, postgresLifecycleFixture{opTable})
	require.NoError(t, lifecycle.collectOrphan(ctx, third.ID, now, cutoff, nil))
	require.NoFileExists(t, third.Content)
	_, err = q.GetMediaContent(ctx, third.ID)
	require.ErrorIs(t, err, pgx.ErrNoRows)
	require.FileExists(t, second.Content)
}
