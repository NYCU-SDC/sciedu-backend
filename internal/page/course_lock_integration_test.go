//go:build integration

package page

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/stretchr/testify/require"
	"sciedu-backend/internal/materials"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"
)

type courseLockObserver struct {
	*Store
	waiting chan struct{}
}

func (s courseLockObserver) WithinTx(ctx context.Context, fn func(PageQuerier, BlockQuerier) error) error {
	return s.Store.WithinTx(ctx, func(pages PageQuerier, blocks BlockQuerier) error {
		return fn(observedCourseLock{PageQuerier: pages, waiting: s.waiting}, blocks)
	})
}

type observedCourseLock struct {
	PageQuerier
	waiting chan struct{}
}

func (q observedCourseLock) LockCourseForPageReorder(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	close(q.waiting)
	return q.PageQuerier.LockCourseForPageReorder(ctx, id)
}

func TestBlockReorderWaitsForCourseBeforePage(t *testing.T) {
	for _, tc := range []struct {
		name        string
		change      string
		wantGuard   bool
		wantSuccess bool
	}{
		{name: "page deleted", change: "DELETE FROM pages WHERE id = $1"},
		{name: "presentation changed", change: "UPDATE courses SET presentation = '{}'::jsonb, revision = revision + 1 WHERE id = $1", wantGuard: true},
		{name: "page retained", wantSuccess: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := newIntegrationPool(t)
			courseID, pages := seedCourseWithPages(t, pool, "page")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := New(tx).LockCourseForPageReorder(ctx, courseID); err != nil {
				t.Fatal(err)
			}

			var before int64
			if err := tx.QueryRow(ctx, "SELECT revision FROM courses WHERE id = $1", courseID).Scan(&before); err != nil {
				t.Fatal(err)
			}
			store := NewStore(pool)
			waiting := make(chan struct{})
			blocks := NewBlockService(courseLockObserver{Store: store, waiting: waiting}, store, nil, nil, zap.NewNop())
			done := make(chan error, 1)
			go func() {
				_, err := blocks.Reorder(ctx, pages[0], nil)
				done <- err
			}()
			select {
			case <-waiting:
			case err := <-done:
				t.Fatalf("reorder returned before acquiring the course lock: %v", err)
			case <-ctx.Done():
				t.Fatal("reorder did not reach the course lock")
			}

			// NOWAIT makes the regression deterministic: taking the page lock
			// first would leave it held while the course lock is blocked.
			var lockedPage uuid.UUID
			if err := tx.QueryRow(ctx, "SELECT id FROM pages WHERE id = $1 FOR UPDATE NOWAIT", pages[0]).Scan(&lockedPage); err != nil {
				t.Fatalf("course holder could not lock the page: %v", err)
			}
			if tc.change != "" {
				id := pages[0]
				if tc.wantGuard {
					id = courseID
				}
				if _, err := tx.Exec(ctx, tc.change, id); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
					t.Fatalf("lock order deadlocked: %v", err)
				}
				if !tc.wantSuccess && !tc.wantGuard && !isNotFoundError(err) {
					t.Fatalf("expected the deleted page to return not found: %v", err)
				}
				if (err == nil) != tc.wantSuccess || errors.Is(err, errEditorDocumentRequired) != tc.wantGuard {
					t.Fatalf("unexpected reorder result: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("reorder did not finish after course commit")
			}
			want := before
			if tc.wantSuccess || tc.wantGuard {
				want++
			}
			var actual int64
			if err := pool.QueryRow(ctx, "SELECT revision FROM courses WHERE id = $1", courseID).Scan(&actual); err != nil || actual != want {
				t.Fatalf("revision = %d, want %d, error: %v", actual, want, err)
			}
		})
	}
}

func TestEditorSaveSerializesLegacyBlockReorder(t *testing.T) {
	pool := newIntegrationPool(t)
	courseID, pages := seedCourseWithPages(t, pool, "Legacy")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var actorID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "INSERT INTO users (name, email, roles) VALUES ('phase0', $1, ARRAY['EXPERIMENTER']::user_role[]) RETURNING id", uuid.NewString()+"@example.com").Scan(&actorID))
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := pool.Exec(cleanupCtx, "DELETE FROM idempotency_records WHERE actor_id = $1", actorID)
		if err != nil {
			t.Error(err)
		}
		_, err = pool.Exec(cleanupCtx, "DELETE FROM users WHERE id = $1", actorID)
		if err != nil {
			t.Error(err)
		}
	})

	pageTx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = pageTx.Rollback(ctx) }()
	_, err = New(pageTx).LockPageForBlockReorder(ctx, pages[0])
	require.NoError(t, err)
	var holderPID int32
	require.NoError(t, pageTx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&holderPID))

	input := materials.SaveInput{
		CourseID: courseID, ActorID: actorID, Method: "PUT",
		Path: "/api/courses/" + courseID.String() + "/editor", IdempotencyKey: uuid.New(),
		RawBody: []byte(`{"expectedRevision":1,"document":{"schemaVersion":2,"code":"editor-lock-test","title":"Saved","presentation":{"version":2,"profile":"general","navigation":"stepper","chatAppearance":null},"pages":[]}}`),
	}
	require.NoError(t, json.Unmarshal(input.RawBody, &input.Request))
	saveDone := make(chan error, 1)
	go func() {
		_, err := materials.NewService(materials.NewStore(pool), nil).SaveDocument(ctx, input)
		saveDone <- err
	}()

	waitForDatabaseBlocker := func(blockerPID int32) int32 {
		t.Helper()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			var waitingPID int32
			err := pool.QueryRow(ctx, `
				SELECT COALESCE(min(pid), 0) FROM pg_stat_activity
				WHERE $1 = ANY(pg_blocking_pids(pid))
			`, blockerPID).Scan(&waitingPID)
			require.NoError(t, err)
			if waitingPID != 0 {
				return waitingPID
			}
			select {
			case <-ctx.Done():
				t.Fatal("expected PostgreSQL lock wait did not occur")
			case <-ticker.C:
			}
		}
	}

	savePID := waitForDatabaseBlocker(holderPID)
	reorderDone := make(chan error, 1)
	go func() {
		store := NewStore(pool)
		_, err := NewBlockService(store, store, nil, nil, zap.NewNop()).Reorder(ctx, pages[0], nil)
		reorderDone <- err
	}()
	waitForDatabaseBlocker(savePID)
	require.NoError(t, pageTx.Commit(ctx))

	select {
	case err := <-saveDone:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("editor save did not finish")
	}
	select {
	case err := <-reorderDone:
		require.ErrorIs(t, err, errEditorDocumentRequired)
	case <-ctx.Done():
		t.Fatal("legacy reorder did not finish")
	}
	var revision int64
	require.NoError(t, pool.QueryRow(ctx, "SELECT revision FROM courses WHERE id = $1", courseID).Scan(&revision))
	require.EqualValues(t, 2, revision)
}

func TestLegacyReferencesRespectCourseUsage(t *testing.T) {
	pool := newIntegrationPool(t)
	for _, state := range []string{"USED", "UNKNOWN"} {
		t.Run(state, func(t *testing.T) {
			id, pages := seedCourseWithPages(t, pool, "legacy")
			ctx := t.Context()
			_, err := pool.Exec(ctx, "UPDATE course_resource_state SET usage_state=$1 WHERE course_id=$2", state, id)
			require.NoError(t, err)
			store := NewStore(pool)
			err = store.WithinTx(ctx, func(q PageQuerier, _ BlockQuerier) error {
				return guardPageMutation(ctx, q, pages[0], zap.NewNop())
			})
			require.ErrorIs(t, err, errCourseNotEditable)
			var revision int64
			require.NoError(t, pool.QueryRow(ctx, "SELECT revision FROM courses WHERE id=$1", id).Scan(&revision))
			require.EqualValues(t, 1, revision)
		})
	}
}
