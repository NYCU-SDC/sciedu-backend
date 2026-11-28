package materials

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const uniqueViolationCode = "23505"

type transactionDB interface {
	DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Store owns persistence for the v2 course document (editor read/save, copy).
//
// The editor endpoints reuse the existing courses / pages / page_blocks /
// contents tables plus the v2 columns added in migration 22; there is no
// parallel v2 table set. Document assembly/disassembly queries land in later
// phases. Phase 1 provides the write-path primitives: the document header read,
// the optimistic-lock revision bump, and idempotency replay records.
type Store struct {
	queries *Queries
	db      transactionDB
}

func NewStore(db transactionDB) *Store {
	return &Store{queries: New(db), db: db}
}

// CourseDocumentHeader reads the v2 course fields used by the editor snapshot and
// by the write-path revision/editability checks.
func (s *Store) CourseDocumentHeader(ctx context.Context, id uuid.UUID) (Course, error) {
	course, err := s.queries.GetCourseDocumentHeader(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Course{}, ErrNotFound
		}
		return Course{}, err
	}
	return course, nil
}

// PagesForDocument returns a course's pages (with presentation) in display order.
func (s *Store) PagesForDocument(ctx context.Context, courseID uuid.UUID) ([]ListPagesForDocumentRow, error) {
	return s.queries.ListPagesForDocument(ctx, courseID)
}

// BlocksForDocument returns every block across a course's pages in display order.
func (s *Store) BlocksForDocument(ctx context.Context, courseID uuid.UUID) ([]PageBlock, error) {
	return s.queries.ListBlocksForDocument(ctx, courseID)
}

// ContentsByIDs hydrates referenced TEXT/MEDIA resources.
func (s *Store) ContentsByIDs(ctx context.Context, ids []uuid.UUID) ([]Content, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return s.queries.ListContentsByIDs(ctx, ids)
}

// QuestionsByIDs hydrates referenced questions, excluding correct answers.
func (s *Store) QuestionsByIDs(ctx context.Context, ids []uuid.UUID) ([]ListQuestionsByIDsRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return s.queries.ListQuestionsByIDs(ctx, ids)
}

// OptionsByQuestionIDs returns choice options for the given questions.
func (s *Store) OptionsByQuestionIDs(ctx context.Context, ids []uuid.UUID) ([]ListOptionsByQuestionIDsRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return s.queries.ListOptionsByQuestionIDs(ctx, ids)
}

// BumpCourseRevision advances the revision only when expectedRevision still
// matches. A concurrent write (no row) surfaces as ErrRevisionConflict.
func (s *Store) BumpCourseRevision(ctx context.Context, id uuid.UUID, expectedRevision int64) (int64, error) {
	row, err := s.queries.BumpCourseRevision(ctx, BumpCourseRevisionParams{ID: id, Revision: expectedRevision})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, ErrRevisionConflict
		}
		return 0, err
	}
	return row.Revision, nil
}

// ClaimIdempotencyKey records an in-flight request for the given scope. A
// duplicate scope+key returns the existing record and claimed=false so the
// caller can replay or reject; claimed=true means this request owns the key.
func (s *Store) ClaimIdempotencyKey(ctx context.Context, params InsertIdempotencyRecordParams) (record IdempotencyRecord, claimed bool, err error) {
	record, err = s.queries.InsertIdempotencyRecord(ctx, params)
	if err == nil {
		return record, true, nil
	}

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == uniqueViolationCode {
		existing, getErr := s.queries.GetIdempotencyRecord(ctx, GetIdempotencyRecordParams{
			ActorID:        params.ActorID,
			Method:         params.Method,
			Path:           params.Path,
			IdempotencyKey: params.IdempotencyKey,
		})
		if getErr != nil {
			return IdempotencyRecord{}, false, getErr
		}
		return existing, false, nil
	}
	return IdempotencyRecord{}, false, err
}

// CompleteIdempotencyRecord stores the final response so a later same-key
// request can replay it.
func (s *Store) CompleteIdempotencyRecord(ctx context.Context, id uuid.UUID, responseStatus int32, responseBody []byte) error {
	_, err := s.queries.CompleteIdempotencyRecord(ctx, CompleteIdempotencyRecordParams{
		ID:             id,
		ResponseStatus: pgInt4(responseStatus),
		ResponseBody:   responseBody,
	})
	return err
}
