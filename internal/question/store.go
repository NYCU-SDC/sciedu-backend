package question

import (
	"context"

	"github.com/jackc/pgx/v5"
)

type transactionDB interface {
	DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

type Store struct {
	*Queries
	db transactionDB
}

func NewStore(db transactionDB) *Store {
	return &Store{
		Queries: New(db),
		db:      db,
	}
}

func (s *Store) WithinTx(ctx context.Context, fn func(QuestionQuerier, OptionQuerier) error) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	q := s.WithTx(tx)
	// A statement after a mutation lock waits must observe a fresh snapshot,
	// including submissions that committed while the lock was held elsewhere.
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return err
	}
	if err := fn(q, q); err != nil {
		return err
	}

	return tx.Commit(ctx)
}
