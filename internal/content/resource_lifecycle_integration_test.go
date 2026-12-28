//go:build integration

package content

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type postgresLifecycleFixture struct{ table string }

type lifecycleBetweenTransactions struct {
	lifecycleStore
	calls         int
	beforeCleanup func() error
}

func (s *lifecycleBetweenTransactions) withinLifecycleTx(ctx context.Context, run func(lifecycleTx) error) error {
	s.calls++
	if s.calls == 2 {
		if err := s.beforeCleanup(); err != nil {
			return err
		}
	}
	return s.lifecycleStore.withinLifecycleTx(ctx, run)
}

func (f postgresLifecycleFixture) lookup(ctx context.Context, tx pgx.Tx, id uuid.UUID, kind string) (ReferenceState, error) {
	var exists bool
	err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+f.table+" WHERE id=$1 AND kind=$2)", id, kind).Scan(&exists)
	if err != nil {
		return ReferencesUnknown, err
	}
	if exists {
		return ReferencesPresent, nil
	}
	return ReferencesAbsent, nil
}

func (f postgresLifecycleFixture) ContextReferences(ctx context.Context, tx pgx.Tx, id uuid.UUID) (ReferenceState, error) {
	return f.lookup(ctx, tx, id, "context")
}

func (f postgresLifecycleFixture) UnfinishedOperations(ctx context.Context, tx pgx.Tx, id uuid.UUID) (ReferenceState, error) {
	return f.lookup(ctx, tx, id, "operation")
}

func TestTextLifecycleAndCollectionPostgres(t *testing.T) {
	dsn := os.Getenv("RESOURCE_LIFECYCLE_INTEGRATION_DATABASE_URL")
	if dsn == "" {
		t.Skip("use a disposable PostgreSQL database migrated through 30")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", cfg.ConnConfig.Host)
	require.Regexp(t, "^sciedu147_.*_fresh$", cfg.ConnConfig.Database)
	require.GreaterOrEqual(t, cfg.MaxConns, int32(3))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer pool.Close()
	q := New(pool)
	table := pgx.Identifier{"lifecycle_test_" + uuid.NewString()}.Sanitize()
	_, err = pool.Exec(ctx, "CREATE TABLE "+table+" (id uuid,kind text,PRIMARY KEY(id,kind))")
	require.NoError(t, err)
	defer func() { _, _ = pool.Exec(context.Background(), "DROP TABLE "+table) }()
	l := NewResourceLifecycle(pool, q, postgresLifecycleFixture{table})
	now := time.Now().UTC().Truncate(time.Microsecond)
	add := func(t *testing.T, kind string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, "INSERT INTO contents(type,content) VALUES ($1,'fixture') RETURNING id", kind).Scan(&id))
		return id
	}
	change := func(tx pgx.Tx, id uuid.UUID, attach bool, at time.Time) error {
		store := postgresLifecycleTx{tx, l.references}
		row, err := store.lockResource(ctx, id)
		if err != nil {
			return err
		}
		if !row.retired.IsZero() {
			return errContentReferenced
		}
		if attach {
			_, err = tx.Exec(ctx, "INSERT INTO "+table+" VALUES ($1,'context')", id)
		} else {
			_, err = tx.Exec(ctx, "DELETE FROM "+table+" WHERE id=$1 AND kind='context'", id)
		}
		if err != nil {
			return err
		}
		return recordTextReferenceChange(ctx, store, id, at)
	}
	t.Run("clock resets after reattachment", func(t *testing.T) {
		id := add(t, "TEXT")
		for i, attach := range []bool{true, false, true, false} {
			at := now.Add(time.Duration(i) * time.Hour)
			require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return change(tx, id, attach, at) }))
			var correct bool
			require.NoError(t, pool.QueryRow(ctx, `SELECT CASE WHEN $2::boolean THEN
				NOT EXISTS (SELECT 1 FROM media_resource_lifecycle WHERE content_id=$1)
				ELSE EXISTS (SELECT 1 FROM media_resource_lifecycle WHERE content_id=$1 AND orphaned_at=$3) END`, id, attach, at).Scan(&correct))
			require.True(t, correct)
		}
	})
	for _, attachFirst := range []bool{true, false} {
		name := "retirement first"
		if attachFirst {
			name = "attachment first"
		}
		t.Run(name, func(t *testing.T) {
			id := add(t, "TEXT")
			holder, err := pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = holder.Rollback(ctx) }()
			var pid int32
			require.NoError(t, holder.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid))
			type outcome struct {
				status string
				err    error
			}
			result := make(chan outcome, 1)
			if attachFirst {
				require.NoError(t, change(holder, id, true, now))
				go func() { status, err := l.retireResource(ctx, id, now); result <- outcome{status, err} }()
			} else {
				store := postgresLifecycleTx{holder, l.references}
				row, err := store.lockResource(ctx, id)
				require.NoError(t, err)
				state, err := resourceReferences(ctx, store, row, true)
				require.NoError(t, err)
				require.Equal(t, ReferencesAbsent, state)
				require.NoError(t, store.markRetired(ctx, id, now))
				go func() {
					result <- outcome{err: pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return change(tx, id, true, now) })}
				}()
			}
			require.Eventually(t, func() bool {
				var blocked bool
				err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
					WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked)
				return err == nil && blocked
			}, 3*time.Second, 20*time.Millisecond)
			require.NoError(t, holder.Commit(ctx))
			select {
			case got := <-result:
				if attachFirst {
					require.NoError(t, got.err)
					require.Equal(t, "referenced", got.status)
				} else {
					require.ErrorIs(t, got.err, errContentReferenced)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var lifecycleRows int
			require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM media_resource_lifecycle WHERE content_id=$1", id).Scan(&lifecycleRows))
			if attachFirst {
				require.Zero(t, lifecycleRows)
			} else {
				require.Equal(t, 1, lifecycleRows)
			}
		})
	}
	t.Run("collection failure, rollback and retry", func(t *testing.T) {
		id := add(t, "MEDIA")
		path := filepath.Join(t.TempDir(), "owned-test-file")
		require.NoError(t, os.WriteFile(path, []byte("media"), 0o600))
		_, err := pool.Exec(ctx, "UPDATE contents SET content=$2 WHERE id=$1", id, path)
		require.NoError(t, err)
		cutoff := now.Add(-orphanRetention)
		_, err = pool.Exec(ctx, "INSERT INTO media_resource_lifecycle(content_id,orphaned_at) VALUES($1,$2)", id, cutoff)
		require.NoError(t, err)
		require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			_, err := (postgresLifecycleTx{tx, l.references}).lockResource(ctx, id)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, "INSERT INTO "+table+" VALUES($1,'operation')", id)
			return err
		}))
		failure := errors.New("simulated storage failure")
		calls := 0
		remove := func(_ context.Context, candidate string) error {
			require.Equal(t, path, candidate)
			calls++
			if calls == 1 {
				return failure
			}
			return os.Remove(candidate)
		}
		require.NoError(t, l.collectOrphan(ctx, id, now, cutoff, remove))
		require.Zero(t, calls)
		require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			_, err := (postgresLifecycleTx{tx, l.references}).lockResource(ctx, id)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, "DELETE FROM "+table+" WHERE id=$1", id)
			return err
		}))
		require.NoError(t, l.collectOrphan(ctx, id, now, cutoff.Add(-time.Microsecond), remove))
		require.Zero(t, calls)
		between := &ResourceLifecycle{store: &lifecycleBetweenTransactions{
			lifecycleStore: l.store, beforeCleanup: func() error {
				return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
					if _, err := (postgresLifecycleTx{tx, l.references}).lockResource(ctx, id); err != nil {
						return err
					}
					_, err := tx.Exec(ctx, "INSERT INTO "+table+" VALUES($1,'operation')", id)
					return err
				})
			},
		}}
		require.NoError(t, between.collectOrphan(ctx, id, now, cutoff, remove))
		require.Zero(t, calls)
		require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := (postgresLifecycleTx{tx, l.references}).lockResource(ctx, id); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "DELETE FROM "+table+" WHERE id=$1 AND kind='operation'", id)
			return err
		}))
		require.ErrorIs(t, l.collectOrphan(ctx, id, now, cutoff, remove), failure)
		require.FileExists(t, path)
		// A real FK rejects the DB delete after the test-owned file is removed.
		dependency := pgx.Identifier{"lifecycle_delete_guard_" + uuid.NewString()}.Sanitize()
		_, err = pool.Exec(ctx, "CREATE TABLE "+dependency+" (id uuid REFERENCES contents(id))")
		require.NoError(t, err)
		defer func() { _, _ = pool.Exec(context.Background(), "DROP TABLE "+dependency) }()
		_, err = pool.Exec(ctx, "INSERT INTO "+dependency+" VALUES($1)", id)
		require.NoError(t, err)
		require.Error(t, l.collectOrphan(ctx, id, now, cutoff, remove))
		_, err = os.Stat(path)
		require.ErrorIs(t, err, fs.ErrNotExist)
		retired, err := q.isMediaRetired(ctx, id)
		require.NoError(t, err)
		require.True(t, retired)
		_, err = pool.Exec(ctx, "DELETE FROM "+dependency+" WHERE id=$1", id)
		require.NoError(t, err)
		require.NoError(t, l.collectOrphan(ctx, id, now, cutoff, remove))
		require.NoError(t, l.collectOrphan(ctx, id, now, cutoff, remove))
		require.Equal(t, 3, calls)
	})
}

func TestPendingEditorSaveProtectsOrphan(t *testing.T) {
	dsn := os.Getenv("RESOURCE_LIFECYCLE_INTEGRATION_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	defer pool.Close()
	actor := uuid.New()
	_, err = pool.Exec(ctx, "INSERT INTO users(id,email,name,roles) VALUES ($1,$2,'editor',ARRAY['ADMIN']::user_role[])", actor, actor.String()+"@example.test")
	require.NoError(t, err)
	q := New(pool)
	l := NewResourceLifecycle(pool, q, DocumentReferences{})
	now := time.Now()
	cutoff := now.Add(-orphanRetention)
	row, err := q.CreateTextContent(ctx, "pending")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "INSERT INTO media_resource_lifecycle(content_id,orphaned_at) VALUES ($1,$2)", row.ID, cutoff)
	require.NoError(t, err)
	claim, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = claim.Rollback(ctx) }()
	var pid int32
	require.NoError(t, claim.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	_, err = claim.Exec(ctx, `INSERT INTO idempotency_records(actor_id, method, path, idempotency_key, request_fingerprint, pending_content_ids)
        VALUES ($1,'PUT','/editor',gen_random_uuid(),'test',ARRAY[$2::uuid])`, actor, row.ID)
	require.NoError(t, err)
	collected := make(chan error, 1)
	go func() { collected <- l.collectOrphan(ctx, row.ID, now, cutoff, nil) }()
	require.Eventually(t, func() bool {
		var blocked bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
            WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked)
		return err == nil && blocked
	}, 3*time.Second, 20*time.Millisecond)
	require.NoError(t, claim.Commit(ctx))
	require.NoError(t, <-collected)
	outcome, err := l.retireResource(ctx, row.ID, now)
	require.NoError(t, err)
	require.Equal(t, "pending", outcome)
	require.NoError(t, l.collectOrphan(ctx, row.ID, now, cutoff, nil))
	_, err = q.GetTextContent(ctx, row.ID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "DELETE FROM idempotency_records WHERE actor_id=$1", actor)
	require.NoError(t, err)
	require.NoError(t, l.collectOrphan(ctx, row.ID, now, cutoff, nil))
	_, err = q.GetTextContent(ctx, row.ID)
	require.ErrorIs(t, err, pgx.ErrNoRows)
}
