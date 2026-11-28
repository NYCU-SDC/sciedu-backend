package materials

import "github.com/jackc/pgx/v5/pgxpool"

// Store owns persistence for the v2 course document (editor read/save, copy).
//
// Phase 0 keeps only the pool handle. Phase 1 introduces the sqlc Queries, the
// transactionDB interface (DBTX + Begin) and the document schema (courses
// revision/presentation/preset columns, page presentation JSONB,
// idempotency_records). The editor endpoints reuse the existing pages /
// page_blocks / contents tables rather than a parallel v2 table set.
type Store struct {
	pool *pgxpool.Pool
}

func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}
