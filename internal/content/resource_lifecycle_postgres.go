package content

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type postgresLifecycleStore struct {
	db         uploadTransactions
	q          *Queries
	references LifecycleReferences
}

type postgresLifecycleTx struct {
	tx         pgx.Tx
	references LifecycleReferences
}

func (s postgresLifecycleStore) withinLifecycleTx(ctx context.Context, fn func(lifecycleTx) error) error {
	return pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		return fn(postgresLifecycleTx{tx, s.references})
	})
}

// Migration 30's historically named table is keyed by contents.id, so it can
// record the same lifecycle for TEXT without a second persistence mechanism.
func (s postgresLifecycleStore) orphanCandidates(ctx context.Context, cutoff time.Time, after uuid.UUID, limit int) ([]uuid.UUID, error) {
	rows, err := s.q.db.Query(ctx, `SELECT content_id FROM media_resource_lifecycle
		WHERE orphaned_at <= $1 AND ($2 = '00000000-0000-0000-0000-000000000000'::uuid OR content_id > $2)
		ORDER BY content_id LIMIT $3`, cutoff, after, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

func (q postgresLifecycleTx) lockResource(ctx context.Context, id uuid.UUID) (lifecycleResource, error) {
	r := lifecycleResource{id: id}
	if err := q.tx.QueryRow(ctx, `SELECT type, content, legacy_shared FROM contents WHERE id=$1 FOR UPDATE`, id).Scan(&r.kind, &r.path, &r.legacy); err != nil {
		return r, err
	}
	// Read lifecycle state in a fresh snapshot after any wait on the row.
	var orphaned, retired pgtype.Timestamptz
	err := q.tx.QueryRow(ctx, `SELECT l.orphaned_at, l.retired_at FROM contents c
		LEFT JOIN media_resource_lifecycle l ON l.content_id = c.id WHERE c.id=$1`, id).
		Scan(&orphaned, &retired)
	r.orphaned, r.retired = orphaned.Time, retired.Time
	return r, err
}

func (q postgresLifecycleTx) pageBlockReferences(ctx context.Context, id uuid.UUID) (bool, error) {
	var found bool
	err := q.tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM page_blocks WHERE content_id=$1)", id).Scan(&found)
	return found, err
}

func (q postgresLifecycleTx) contextReferences(ctx context.Context, id uuid.UUID) (ReferenceState, error) {
	if q.references == nil {
		return ReferencesUnknown, nil
	}
	return q.references.ContextReferences(ctx, q.tx, id)
}

func (q postgresLifecycleTx) unfinishedOperations(ctx context.Context, id uuid.UUID) (ReferenceState, error) {
	if q.references == nil {
		return ReferencesUnknown, nil
	}
	return q.references.UnfinishedOperations(ctx, q.tx, id)
}

func (q postgresLifecycleTx) markOrphan(ctx context.Context, id uuid.UUID, now time.Time) error {
	_, err := q.tx.Exec(ctx, `INSERT INTO media_resource_lifecycle (content_id, orphaned_at)
		VALUES ($1,$2) ON CONFLICT (content_id) DO NOTHING`, id, now)
	return err
}

func (q postgresLifecycleTx) clearOrphan(ctx context.Context, id uuid.UUID) error {
	_, err := q.tx.Exec(ctx, `DELETE FROM media_resource_lifecycle WHERE content_id=$1 AND retired_at IS NULL`, id)
	return err
}

func (q postgresLifecycleTx) markRetired(ctx context.Context, id uuid.UUID, now time.Time) error {
	_, err := q.tx.Exec(ctx, `INSERT INTO media_resource_lifecycle (content_id, orphaned_at, retired_at)
		VALUES ($1,$2,$2) ON CONFLICT (content_id) DO UPDATE SET retired_at=EXCLUDED.retired_at`, id, now)
	return err
}

func (q postgresLifecycleTx) deleteResource(ctx context.Context, id uuid.UUID) error {
	_, err := q.tx.Exec(ctx, "DELETE FROM contents WHERE id=$1", id)
	return err
}

// DocumentReferences consults the same relations maintained by the editor's
// save, copy and cascade paths. Resource creation publishes its replay and
// resource together, so it has no separate pending reference.
type DocumentReferences struct{}

func (DocumentReferences) ContextReferences(ctx context.Context, tx pgx.Tx, id uuid.UUID) (ReferenceState, error) {
	return referenceState(tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM page_context_texts WHERE text_content_id=$1)", id))
}

func (DocumentReferences) UnfinishedOperations(ctx context.Context, tx pgx.Tx, id uuid.UUID) (ReferenceState, error) {
	return referenceState(tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM idempotency_records
        WHERE status='IN_PROGRESS' AND pending_content_ids @> ARRAY[$1::uuid])`, id))
}

func referenceState(row pgx.Row) (ReferenceState, error) {
	var found bool
	if err := row.Scan(&found); err != nil {
		return ReferencesUnknown, err
	}
	if found {
		return ReferencesPresent, nil
	}
	return ReferencesAbsent, nil
}
