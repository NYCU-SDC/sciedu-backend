//go:build integration

package page

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestPageDeleteAndMediaBlockCreatePostgres(t *testing.T) {
	pool := newIntegrationPool(t)
	for _, deleteFirst := range []bool{true, false} {
		name := "create first"
		if deleteFirst {
			name = "delete first"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			_, pages := seedCourseWithPages(t, pool, "lock order")
			pageID := pages[0]
			media := []uuid.UUID{uuid.New(), uuid.New()}
			// Store the larger ID first so cascade order cannot stand in for
			// the explicit media lock order.
			if media[0].String() < media[1].String() {
				media[0], media[1] = media[1], media[0]
			}
			q := New(pool)
			for i, id := range media {
				_, err := pool.Exec(ctx, "INSERT INTO contents(id,type,content) VALUES ($1,'MEDIA','fixture')", id)
				require.NoError(t, err)
				_, err = q.CreateContentBlock(ctx, CreateContentBlockParams{PageID: pageID, ContentID: toPgUUID(id), DisplayOrder: int32(i)})
				require.NoError(t, err)
			}
			holder, err := pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = holder.Rollback(ctx) }()
			var pid int32
			require.NoError(t, holder.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid))
			first := New(holder)
			arg := CreateContentBlockParams{PageID: pageID, ContentID: toPgUUID(media[0]), DisplayOrder: 2}
			result := make(chan error, 1)
			if deleteFirst {
				_, err = first.LockPageForBlockReorder(ctx, pageID)
				require.NoError(t, err)
				go func() { _, err := q.CreateContentBlock(ctx, arg); result <- err }()
			} else {
				_, err = first.CreateContentBlock(ctx, arg)
				require.NoError(t, err)
				go func() { _, err := q.DeletePage(ctx, pageID); result <- err }()
			}
			require.Eventually(t, func() bool {
				var blocked bool
				err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
					WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked)
				return err == nil && blocked
			}, 3*time.Second, 20*time.Millisecond)
			if deleteFirst {
				_, err = first.DeletePage(ctx, pageID)
				require.NoError(t, err)
			}
			require.NoError(t, holder.Commit(ctx))
			select {
			case err := <-result:
				if deleteFirst {
					var pgErr *pgconn.PgError
					require.ErrorAs(t, err, &pgErr)
					require.Equal(t, "23503", pgErr.Code)
				} else {
					require.NoError(t, err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var blocks, retained int
			require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM page_blocks WHERE page_id=$1", pageID).Scan(&blocks))
			require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM media_resource_lifecycle WHERE content_id=ANY($1) AND retired_at IS NULL", media).Scan(&retained))
			require.Zero(t, blocks)
			require.Equal(t, 2, retained)
		})
	}
}

func TestPageCascadeLocksMediaInUUIDOrderPostgres(t *testing.T) {
	pool := newIntegrationPool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, pages := seedCourseWithPages(t, pool, "ordered cascade")
	pageID := pages[0]
	low, high := uuid.New(), uuid.New()
	if low.String() > high.String() {
		low, high = high, low
	}
	q := New(pool)
	for i, id := range []uuid.UUID{high, low} {
		_, err := pool.Exec(ctx, "INSERT INTO contents(id,type,content) VALUES ($1,'MEDIA','fixture')", id)
		require.NoError(t, err)
		_, err = q.CreateContentBlock(ctx, CreateContentBlockParams{PageID: pageID, ContentID: toPgUUID(id), DisplayOrder: int32(i)})
		require.NoError(t, err)
	}
	holder, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback(ctx) }()
	var pid int32
	require.NoError(t, holder.QueryRow(ctx, "SELECT pg_backend_pid() FROM contents WHERE id=$1 FOR UPDATE", low).Scan(&pid))
	result := make(chan error, 1)
	go func() { _, err := q.DeletePage(ctx, pageID); result <- err }()
	require.Eventually(t, func() bool {
		var blocked bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked)
		return err == nil && blocked
	}, 3*time.Second, 20*time.Millisecond)
	// The cascade waits on the lower ID while the higher ID remains unlocked.
	var locked uuid.UUID
	require.NoError(t, holder.QueryRow(ctx, "SELECT id FROM contents WHERE id=$1 FOR UPDATE NOWAIT", high).Scan(&locked))
	require.Equal(t, high, locked)
	require.NoError(t, holder.Commit(ctx))
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
