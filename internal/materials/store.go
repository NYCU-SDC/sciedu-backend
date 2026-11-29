package materials

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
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

// ReleaseIdempotencyKey removes an in-progress claim whose request failed, so a
// retry with the same key can reclaim it.
func (s *Store) ReleaseIdempotencyKey(ctx context.Context, id uuid.UUID) error {
	return s.queries.DeleteIdempotencyRecord(ctx, id)
}

// SaveDocument atomically replaces a course's pages, blocks, metadata,
// presentation and preset. It locks and bumps the revision (ErrRevisionConflict
// on a stale expected revision), verifies referenced resources exist
// (ErrInvalidReference), writes the new snapshot, then re-reads it inside the
// same transaction so the returned parts reflect exactly what was committed.
func (s *Store) SaveDocument(ctx context.Context, courseID uuid.UUID, expectedRevision int64, doc normalizedDoc) (documentParts, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return documentParts{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.queries.WithTx(tx)

	// Deferrable unique (page/block display_order) so mid-transaction reorders
	// don't trip on transient collisions.
	if _, err := tx.Exec(ctx, "SET CONSTRAINTS ALL DEFERRED"); err != nil {
		return documentParts{}, err
	}

	if err := verifyResources(ctx, q, doc); err != nil {
		return documentParts{}, err
	}

	// Reuse-after-deletion guard: a page/block id retired by an earlier save of
	// this course may not reappear. Node ids live in opaque JSONB and are
	// regenerated freely, so they are not tracked here.
	incomingSet := map[uuid.UUID]struct{}{}
	incoming := make([]uuid.UUID, 0)
	for _, pg := range doc.pages {
		incomingSet[pg.id] = struct{}{}
		incoming = append(incoming, pg.id)
		for _, b := range pg.blocks {
			incomingSet[b.id] = struct{}{}
			incoming = append(incoming, b.id)
		}
	}
	if len(incoming) > 0 {
		reused, err := q.CountRetiredIDsInSet(ctx, CountRetiredIDsInSetParams{CourseID: courseID, Column2: incoming})
		if err != nil {
			return documentParts{}, err
		}
		if reused > 0 {
			return documentParts{}, fmt.Errorf("%w: reuse of a deleted page or block id", ErrInvalidInput)
		}
	}
	currentPages, err := q.ListCoursePageIDs(ctx, courseID)
	if err != nil {
		return documentParts{}, err
	}
	currentBlocks, err := q.ListCourseBlockIDs(ctx, courseID)
	if err != nil {
		return documentParts{}, err
	}

	description := pgText(doc.description)
	presetID := pgText(doc.presetID)
	if _, err := q.SaveCourseDocument(ctx, SaveCourseDocumentParams{
		ID:              courseID,
		Revision:        expectedRevision,
		Code:            doc.code,
		Title:           doc.title,
		Description:     description,
		Presentation:    doc.presentation,
		PresetSelection: doc.presetSelection,
		PresetID:        presetID,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return documentParts{}, ErrRevisionConflict
		}
		return documentParts{}, err
	}

	pageIDs := make([]uuid.UUID, 0, len(doc.pages))
	blockIDs := make([]uuid.UUID, 0)
	for _, pg := range doc.pages {
		if err := q.UpsertDocumentPage(ctx, UpsertDocumentPageParams{
			ID:           pg.id,
			CourseID:     courseID,
			Title:        pg.title,
			DisplayOrder: pg.displayOrder,
			Presentation: pg.presentation,
		}); err != nil {
			return documentParts{}, err
		}
		pageIDs = append(pageIDs, pg.id)
	}
	if err := q.DeleteDocumentPagesNotIn(ctx, DeleteDocumentPagesNotInParams{CourseID: courseID, Column2: pageIDs}); err != nil {
		return documentParts{}, err
	}

	for _, pg := range doc.pages {
		for _, b := range pg.blocks {
			contentID, questionID := blockResourceColumns(b)
			if err := q.UpsertDocumentBlock(ctx, UpsertDocumentBlockParams{
				ID:           b.id,
				PageID:       b.pageID,
				ContentID:    contentID,
				QuestionID:   questionID,
				DisplayOrder: b.displayOrder,
				Required:     b.required,
			}); err != nil {
				return documentParts{}, err
			}
			blockIDs = append(blockIDs, b.id)
		}
	}
	if err := q.DeleteDocumentBlocksNotIn(ctx, DeleteDocumentBlocksNotInParams{CourseID: courseID, Column2: blockIDs}); err != nil {
		return documentParts{}, err
	}

	// Retire ids that existed before this save but are absent from the new snapshot.
	retired := make([]uuid.UUID, 0)
	for _, id := range currentPages {
		if _, kept := incomingSet[id]; !kept {
			retired = append(retired, id)
		}
	}
	for _, id := range currentBlocks {
		if _, kept := incomingSet[id]; !kept {
			retired = append(retired, id)
		}
	}
	if len(retired) > 0 {
		if err := q.RecordRetiredIDs(ctx, RecordRetiredIDsParams{CourseID: courseID, Column2: retired}); err != nil {
			return documentParts{}, err
		}
	}

	parts, err := readParts(ctx, q, courseID)
	if err != nil {
		return documentParts{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return documentParts{}, err
	}
	return parts, nil
}

// CopyDocument copies a source course's consistent snapshot into a brand-new
// unlocked DRAFT at revision 1. All page/block/node/question/option ids are
// regenerated and answer references remapped; immutable TEXT/MEDIA content is
// shared. Student answers, progress, experiment links, chats and correct answers
// are never copied. It reports whether the source had graded answers so the
// caller can attach a CORRECT_ANSWER_NOT_COPIED warning. A stale expected source
// revision returns ErrRevisionConflict; a duplicate code returns ErrCodeConflict.
func (s *Store) CopyDocument(ctx context.Context, sourceID, newCourseID uuid.UUID, req copyRequest) (documentParts, bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return documentParts{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.queries.WithTx(tx)

	header, err := q.GetCourseDocumentHeader(ctx, sourceID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return documentParts{}, false, ErrNotFound
		}
		return documentParts{}, false, err
	}
	if len(header.Presentation) == 0 {
		// Legacy source: projection/conversion is deferred.
		return documentParts{}, false, ErrUnsupportedVersion
	}
	if header.Revision != req.ExpectedSourceRevision {
		return documentParts{}, false, ErrRevisionConflict
	}

	pages, err := q.ListPagesForDocument(ctx, sourceID)
	if err != nil {
		return documentParts{}, false, err
	}
	blocks, err := q.ListBlocksForDocument(ctx, sourceID)
	if err != nil {
		return documentParts{}, false, err
	}

	maps := idMaps{
		page:  make(map[uuid.UUID]uuid.UUID, len(pages)),
		block: make(map[uuid.UUID]uuid.UUID, len(blocks)),
	}
	for _, pg := range pages {
		maps.page[pg.ID] = uuid.New()
	}
	questionMap := map[uuid.UUID]uuid.UUID{}
	for _, b := range blocks {
		maps.block[b.ID] = uuid.New()
		if b.QuestionID.Valid {
			questionMap[uuid.UUID(b.QuestionID.Bytes)] = uuid.Nil
		}
	}

	hadCorrectAnswers, err := s.copyQuestions(ctx, q, questionMap)
	if err != nil {
		return documentParts{}, false, err
	}

	if err := q.InsertCopiedCourse(ctx, InsertCopiedCourseParams{
		ID:              newCourseID,
		Code:            req.Code,
		Title:           req.Title,
		Description:     header.Description,
		Presentation:    header.Presentation,
		PresetSelection: header.PresetSelection,
		PresetID:        header.PresetID,
	}); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == uniqueViolationCode {
			return documentParts{}, false, ErrCodeConflict
		}
		return documentParts{}, false, err
	}

	for _, pg := range pages {
		remapped, err := remapPagePresentation(pg.Presentation, maps)
		if err != nil {
			return documentParts{}, false, err
		}
		if err := q.UpsertDocumentPage(ctx, UpsertDocumentPageParams{
			ID:           maps.page[pg.ID],
			CourseID:     newCourseID,
			Title:        pg.Title,
			DisplayOrder: pg.DisplayOrder,
			Presentation: remapped,
		}); err != nil {
			return documentParts{}, false, err
		}
	}

	for _, b := range blocks {
		var contentID, questionID pgtype.UUID
		if b.ContentID.Valid {
			contentID = b.ContentID // shared immutable content
		}
		if b.QuestionID.Valid {
			questionID = pgtype.UUID{Bytes: questionMap[uuid.UUID(b.QuestionID.Bytes)], Valid: true}
		}
		if err := q.UpsertDocumentBlock(ctx, UpsertDocumentBlockParams{
			ID:           maps.block[b.ID],
			PageID:       maps.page[b.PageID],
			ContentID:    contentID,
			QuestionID:   questionID,
			DisplayOrder: b.DisplayOrder,
			Required:     b.Required,
		}); err != nil {
			return documentParts{}, false, err
		}
	}

	parts, err := readParts(ctx, q, newCourseID)
	if err != nil {
		return documentParts{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return documentParts{}, false, err
	}
	return parts, hadCorrectAnswers, nil
}

// SetStatus transitions a v2 course's status under an optimistic revision lock,
// running validate against the same-transaction snapshot before the write so
// publication checks and the status change commit together. A stale expected
// revision returns ErrRevisionConflict; a legacy course returns
// ErrUnsupportedVersion.
func (s *Store) SetStatus(ctx context.Context, courseID uuid.UUID, expectedRevision int64, target CourseStatus, validate func(documentParts) ([]warning, error)) (Course, []warning, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Course{}, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.queries.WithTx(tx)

	parts, err := readParts(ctx, q, courseID)
	if err != nil {
		return Course{}, nil, err
	}
	if len(parts.header.Presentation) == 0 {
		return Course{}, nil, ErrUnsupportedVersion
	}

	warnings, err := validate(parts)
	if err != nil {
		return Course{}, nil, err
	}

	newRevision, err := q.SetCourseStatus(ctx, SetCourseStatusParams{
		ID:       courseID,
		Revision: expectedRevision,
		Status:   target,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Course{}, nil, ErrRevisionConflict
		}
		return Course{}, nil, err
	}

	header := parts.header
	header.Status = target
	header.Revision = newRevision
	if err := tx.Commit(ctx); err != nil {
		return Course{}, nil, err
	}
	return header, warnings, nil
}

// NativeV2Presentation reports whether a course has a persisted v2 presentation
// (vs legacy). ErrNotFound if the course does not exist.
func (s *Store) NativeV2Presentation(ctx context.Context, courseID uuid.UUID) (bool, error) {
	header, err := s.CourseDocumentHeader(ctx, courseID)
	if err != nil {
		return false, err
	}
	return len(header.Presentation) > 0, nil
}

// copyQuestions duplicates each source question and its options under fresh ids
// (filling questionMap in place) and reports whether any source question had a
// correct answer, which is intentionally not copied.
func (s *Store) copyQuestions(ctx context.Context, q *Queries, questionMap map[uuid.UUID]uuid.UUID) (bool, error) {
	if len(questionMap) == 0 {
		return false, nil
	}
	sourceIDs := make([]uuid.UUID, 0, len(questionMap))
	for id := range questionMap {
		sourceIDs = append(sourceIDs, id)
	}

	questions, err := q.ListQuestionsByIDs(ctx, sourceIDs)
	if err != nil {
		return false, err
	}
	options, err := q.ListOptionsByQuestionIDs(ctx, sourceIDs)
	if err != nil {
		return false, err
	}
	correctCount, err := q.CountCorrectAnswersByQuestionIDs(ctx, sourceIDs)
	if err != nil {
		return false, err
	}

	for _, src := range questions {
		newID := uuid.New()
		questionMap[src.ID] = newID
		if err := q.InsertCopiedQuestion(ctx, InsertCopiedQuestionParams{ID: newID, Content: src.Content, Type: src.Type}); err != nil {
			return false, err
		}
	}
	for _, opt := range options {
		newQ, ok := questionMap[opt.QuestionID]
		if !ok || newQ == uuid.Nil {
			return false, fmt.Errorf("%w: option references uncopied question %s", ErrInvalidReference, opt.QuestionID)
		}
		if err := q.InsertCopiedOption(ctx, InsertCopiedOptionParams{ID: uuid.New(), QuestionID: newQ, Content: opt.Content, Label: opt.Label}); err != nil {
			return false, err
		}
	}
	return correctCount > 0, nil
}

// verifyResources rejects blocks that point at non-existent resources or at a
// content row of the wrong type ("fake resource IDs").
func verifyResources(ctx context.Context, q *Queries, doc normalizedDoc) error {
	if err := checkContentType(ctx, q, doc.textResourceIDs, "TEXT"); err != nil {
		return err
	}
	if err := checkContentType(ctx, q, doc.mediaResource, "MEDIA"); err != nil {
		return err
	}
	ids := dedupeUUIDs(doc.questionIDs)
	if len(ids) == 0 {
		return nil
	}
	n, err := q.CountQuestionsByIDs(ctx, ids)
	if err != nil {
		return err
	}
	if int(n) != len(ids) {
		return fmt.Errorf("%w: one or more question resources do not exist", ErrInvalidReference)
	}
	return nil
}

func checkContentType(ctx context.Context, q *Queries, raw []uuid.UUID, kind string) error {
	ids := dedupeUUIDs(raw)
	if len(ids) == 0 {
		return nil
	}
	n, err := q.CountContentsByIDsAndType(ctx, CountContentsByIDsAndTypeParams{Column1: ids, Type: kind})
	if err != nil {
		return err
	}
	if int(n) != len(ids) {
		return fmt.Errorf("%w: one or more %s resources do not exist", ErrInvalidReference, kind)
	}
	return nil
}

// readParts gathers the editor snapshot material for a course from the given
// querier (used inside the save transaction and by the read path).
func readParts(ctx context.Context, q *Queries, courseID uuid.UUID) (documentParts, error) {
	header, err := q.GetCourseDocumentHeader(ctx, courseID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return documentParts{}, ErrNotFound
		}
		return documentParts{}, err
	}
	pages, err := q.ListPagesForDocument(ctx, courseID)
	if err != nil {
		return documentParts{}, err
	}
	blocks, err := q.ListBlocksForDocument(ctx, courseID)
	if err != nil {
		return documentParts{}, err
	}
	contentIDs, questionIDs := collectReferenceIDs(pages, blocks)
	var contents []Content
	if len(contentIDs) > 0 {
		if contents, err = q.ListContentsByIDs(ctx, contentIDs); err != nil {
			return documentParts{}, err
		}
	}
	var questions []ListQuestionsByIDsRow
	var options []ListOptionsByQuestionIDsRow
	if len(questionIDs) > 0 {
		if questions, err = q.ListQuestionsByIDs(ctx, questionIDs); err != nil {
			return documentParts{}, err
		}
		if options, err = q.ListOptionsByQuestionIDs(ctx, questionIDs); err != nil {
			return documentParts{}, err
		}
	}
	return documentParts{
		header:   header,
		pages:    pages,
		blocks:   blocks,
		contents: contents,
		question: questions,
		options:  options,
	}, nil
}

func blockResourceColumns(b normalizedBlock) (content, question pgtype.UUID) {
	id := pgtype.UUID{Bytes: b.resourceID, Valid: true}
	if b.blockType == "QUESTION" {
		return pgtype.UUID{}, id
	}
	return id, pgtype.UUID{}
}

func dedupeUUIDs(ids []uuid.UUID) []uuid.UUID {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[uuid.UUID]struct{}, len(ids))
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}
