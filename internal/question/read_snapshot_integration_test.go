//go:build integration

package question

import (
	"context"
	"testing"

	"sciedu-backend/internal/auth"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"
)

type queryWithConcurrentCommit struct {
	DBTX
	commit func() error
}

type prefetchedQuestionRows struct {
	pgx.Rows
	first bool
}

func (r *prefetchedQuestionRows) Next() bool {
	if r.first {
		r.first = false
		return true
	}
	return r.Rows.Next()
}

func (q queryWithConcurrentCommit) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := q.DBTX.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	first := rows.Next()
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := q.commit(); err != nil {
		rows.Close()
		return nil, err
	}
	return &prefetchedQuestionRows{Rows: rows, first: first}, nil
}

func TestQuestionProjectionDuringConcurrentUpdatePostgres(t *testing.T) {
	_, pool := newQuestionIntegrationStore(t)
	ctx := auth.ContextWithUserID(t.Context(), uuid.New())
	access := auth.ResourceVisibility{Roles: fakeRoleQuerier{roles: []auth.Role{auth.ADMIN}}}
	for _, detail := range []bool{true, false} {
		id := uuid.New()
		_, err := pool.Exec(ctx, "INSERT INTO questions(id,type,content) VALUES ($1,'CHOICE','before')", id)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, "INSERT INTO options(question_id,label,content) VALUES ($1,'B','old B'),($1,'A','old A')", id)
		require.NoError(t, err)
		writer, err := pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = writer.Rollback(context.Background()) }()
		_, err = writer.Exec(ctx, "UPDATE questions SET type='TEXT',content='after' WHERE id=$1", id)
		require.NoError(t, err)
		_, err = writer.Exec(ctx, "DELETE FROM options WHERE question_id=$1", id)
		require.NoError(t, err)

		// Fetch the first server row to establish the statement snapshot,
		// then commit the writer before the generated reader scans any rows.
		r := visibleQuestions{q: New(queryWithConcurrentCommit{DBTX: pool, commit: func() error { return writer.Commit(ctx) }}), access: access}
		filter := pgtype.UUID{Bytes: id, Valid: detail}
		items, err := r.readProjections(ctx, filter)
		require.NoError(t, err)
		var old *questionResponse
		for i := range items {
			if items[i].ID == id {
				old = &items[i]
				break
			}
		}
		require.NotNil(t, old)
		require.Equal(t, "before", old.Content)
		require.Equal(t, "CHOICE", old.Type)
		require.Len(t, old.Options, 2)
		require.Equal(t, "old A", old.Options[0].Content)
		require.Equal(t, "old B", old.Options[1].Content)
		r.q = New(pool)
		items, err = r.readProjections(ctx, pgtype.UUID{Bytes: id, Valid: true})
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.Equal(t, "after", items[0].Content)
		require.Equal(t, "TEXT", items[0].Type)
		require.Empty(t, items[0].Options)
	}
}
