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

type Store struct {
	queries *Queries
	db      transactionDB
}

func NewStore(db transactionDB) *Store {
	return &Store{queries: New(db), db: db}
}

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

func (s *Store) PagesForDocument(ctx context.Context, courseID uuid.UUID) ([]ListPagesForDocumentRow, error) {
	return s.queries.ListPagesForDocument(ctx, courseID)
}

func (s *Store) BlocksForDocument(ctx context.Context, courseID uuid.UUID) ([]PageBlock, error) {
	return s.queries.ListBlocksForDocument(ctx, courseID)
}

func (s *Store) ContentsByIDs(ctx context.Context, ids []uuid.UUID) ([]Content, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return s.queries.ListContentsByIDs(ctx, ids)
}

func (s *Store) QuestionsByIDs(ctx context.Context, ids []uuid.UUID) ([]ListQuestionsByIDsRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return s.queries.ListQuestionsByIDs(ctx, ids)
}

func (s *Store) OptionsByQuestionIDs(ctx context.Context, ids []uuid.UUID) ([]ListOptionsByQuestionIDsRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return s.queries.ListOptionsByQuestionIDs(ctx, ids)
}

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

// ClaimIdempotencyKey returns claimed=false with the existing record on a duplicate scope+key.
func (s *Store) ClaimIdempotencyKey(ctx context.Context, params InsertIdempotencyRecordParams) (record IdempotencyRecord, claimed bool, err error) {
	if params.PendingContentIds == nil {
		params.PendingContentIds = []uuid.UUID{}
	}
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

func (s *Store) CompleteIdempotencyRecord(ctx context.Context, id uuid.UUID, responseStatus int32, responseBody []byte) error {
	return completeRecord(ctx, s.queries, id, responseStatus, responseBody)
}

func completeRecord(ctx context.Context, q *Queries, id uuid.UUID, responseStatus int32, responseBody []byte) error {
	_, err := q.CompleteIdempotencyRecord(ctx, CompleteIdempotencyRecordParams{
		ID:             id,
		ResponseStatus: pgInt4(responseStatus),
		ResponseBody:   responseBody,
	})
	return err
}

// ReleaseIdempotencyKey removes a failed in-flight claim so the key can be retried.
func (s *Store) ReleaseIdempotencyKey(ctx context.Context, id uuid.UUID) error {
	return s.queries.DeleteIdempotencyRecord(ctx, id)
}

// SaveDocument atomically replaces a course's pages, blocks, metadata,
// presentation and preset under an optimistic revision lock, then re-reads the
// committed snapshot.
func (s *Store) SaveDocument(ctx context.Context, courseID uuid.UUID, expectedRevision int64, recordID uuid.UUID, doc normalizedDoc, finalize func(documentParts) (int32, []byte, error)) (SaveResult, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return SaveResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.queries.WithTx(tx)

	// Defer display_order uniqueness so reorders don't trip mid-transaction.
	if _, err := tx.Exec(ctx, "SET CONSTRAINTS ALL DEFERRED"); err != nil {
		return SaveResult{}, err
	}

	if _, err := q.LockDocumentCourse(ctx, courseID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SaveResult{}, ErrRevisionConflict
		}
		return SaveResult{}, err
	}

	usage, err := q.DocumentUsage(ctx, courseID)
	if err != nil {
		return SaveResult{}, err
	}
	if usage != "NEVER_USED" {
		return SaveResult{}, ErrCourseNotEditable
	}
	header, err := q.GetCourseDocumentHeader(ctx, courseID)
	if err != nil {
		return SaveResult{}, err
	}
	if header.Revision != expectedRevision {
		return SaveResult{}, ErrRevisionConflict
	}
	ids := append(append([]uuid.UUID{}, doc.textResourceIDs...), doc.mediaResource...)
	if _, err := q.LockDocumentContents(ctx, LockDocumentContentsParams{CourseID: courseID, Ids: ids}); err != nil {
		return SaveResult{}, err
	}
	if err := verifyResources(ctx, q, recordID, doc); err != nil {
		return SaveResult{}, err
	}

	incomingSet := map[uuid.UUID]struct{}{}
	incomingPages := make([]uuid.UUID, 0, len(doc.pages))
	incomingBlocks := make([]uuid.UUID, 0)
	for _, pg := range doc.pages {
		incomingSet[pg.id] = struct{}{}
		incomingPages = append(incomingPages, pg.id)
		for _, b := range pg.blocks {
			incomingSet[b.id] = struct{}{}
			incomingBlocks = append(incomingBlocks, b.id)
		}
	}

	// Reject reuse of a page/block id retired by an earlier save (node ids live in JSONB, untracked).
	incoming := append(append(make([]uuid.UUID, 0, len(incomingPages)+len(incomingBlocks)), incomingPages...), incomingBlocks...)
	if len(incoming) > 0 {
		reused, err := q.CountRetiredIDsInSet(ctx, CountRetiredIDsInSetParams{CourseID: courseID, Column2: incoming})
		if err != nil {
			return SaveResult{}, err
		}
		if reused > 0 {
			return SaveResult{}, fmt.Errorf("%w: reuse of a deleted page or block id", ErrInvalidInput)
		}
	}

	// Reject an incoming id that already belongs to another course; the upsert would otherwise
	// silently steal that page/block without touching the source course's revision.
	if len(incomingPages) > 0 {
		foreign, err := q.CountForeignPageIDs(ctx, CountForeignPageIDsParams{CourseID: courseID, Column2: incomingPages})
		if err != nil {
			return SaveResult{}, err
		}
		if foreign > 0 {
			return SaveResult{}, fmt.Errorf("%w: page id already belongs to another course", ErrInvalidInput)
		}
	}
	if len(incomingBlocks) > 0 {
		foreign, err := q.CountForeignBlockIDs(ctx, CountForeignBlockIDsParams{CourseID: courseID, Column2: incomingBlocks})
		if err != nil {
			return SaveResult{}, err
		}
		if foreign > 0 {
			return SaveResult{}, fmt.Errorf("%w: block id already belongs to another course", ErrInvalidInput)
		}
	}
	currentPages, err := q.ListCoursePageIDs(ctx, courseID)
	if err != nil {
		return SaveResult{}, err
	}
	currentBlocks, err := q.ListCourseBlockIDs(ctx, courseID)
	if err != nil {
		return SaveResult{}, err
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
			return SaveResult{}, ErrRevisionConflict
		}
		return SaveResult{}, err
	}

	pageIDs := make([]uuid.UUID, 0, len(doc.pages))
	blockIDs := make([]uuid.UUID, 0)
	for _, pg := range doc.pages {
		affected, err := q.UpsertDocumentPage(ctx, UpsertDocumentPageParams{
			ID:           pg.id,
			CourseID:     courseID,
			Title:        pg.title,
			DisplayOrder: pg.displayOrder,
			Presentation: pg.presentation,
		})
		if err != nil {
			return SaveResult{}, err
		}
		if affected == 0 {
			return SaveResult{}, fmt.Errorf("%w: page id already belongs to another course", ErrInvalidInput)
		}
		pageIDs = append(pageIDs, pg.id)
	}
	if err := q.DeleteDocumentPagesNotIn(ctx, DeleteDocumentPagesNotInParams{CourseID: courseID, Column2: pageIDs}); err != nil {
		return SaveResult{}, err
	}

	for _, pg := range doc.pages {
		for _, b := range pg.blocks {
			contentID, questionID := blockResourceColumns(b)
			affected, err := q.UpsertDocumentBlock(ctx, UpsertDocumentBlockParams{
				ID:           b.id,
				PageID:       b.pageID,
				ContentID:    contentID,
				QuestionID:   questionID,
				DisplayOrder: b.displayOrder,
				Required:     b.required,
				CourseID:     courseID,
			})
			if err != nil {
				return SaveResult{}, err
			}
			if affected == 0 {
				return SaveResult{}, fmt.Errorf("%w: block id or page reference crosses courses", ErrInvalidInput)
			}
			blockIDs = append(blockIDs, b.id)
		}
	}
	if err := q.DeleteDocumentBlocksNotIn(ctx, DeleteDocumentBlocksNotInParams{CourseID: courseID, Column2: blockIDs}); err != nil {
		return SaveResult{}, err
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
			return SaveResult{}, err
		}
	}

	parts, err := readParts(ctx, q, courseID)
	if err != nil {
		return SaveResult{}, err
	}
	status, body, err := finalize(parts)
	if err != nil {
		return SaveResult{}, err
	}
	// Completing the idempotency record in the same tx keeps the write and its
	// replayable result atomic.
	if err := completeRecord(ctx, q, recordID, status, body); err != nil {
		return SaveResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return SaveResult{}, err
	}
	return SaveResult{Status: int(status), Body: body}, nil
}

// CopyDocument copies a source snapshot into a new unlocked DRAFT: page/block/
// node/question/option ids are regenerated and answer references remapped, while
// immutable TEXT/MEDIA content is shared. It returns whether the source had
// correct answers (not copied).
func (s *Store) CopyDocument(ctx context.Context, sourceID, newCourseID, recordID uuid.UUID, req copyRequest, finalize func(documentParts, bool) (int32, []byte, error)) (SaveResult, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return SaveResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.queries.WithTx(tx)

	if _, err := q.LockDocumentCourse(ctx, sourceID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SaveResult{}, ErrNotFound
		}
		return SaveResult{}, err
	}
	header, err := q.GetCourseDocumentHeader(ctx, sourceID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SaveResult{}, ErrNotFound
		}
		return SaveResult{}, err
	}
	if len(header.Presentation) == 0 {
		// Legacy source; conversion is not implemented yet.
		return SaveResult{}, ErrUnsupportedVersion
	}
	if header.Revision != req.ExpectedSourceRevision {
		return SaveResult{}, ErrRevisionConflict
	}

	pages, err := q.ListPagesForDocument(ctx, sourceID)
	if err != nil {
		return SaveResult{}, err
	}
	blocks, err := q.ListBlocksForDocument(ctx, sourceID)
	if err != nil {
		return SaveResult{}, err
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
		return SaveResult{}, err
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
			return SaveResult{}, ErrCodeConflict
		}
		return SaveResult{}, err
	}

	for _, pg := range pages {
		remapped, err := remapPagePresentation(pg.Presentation, maps)
		if err != nil {
			return SaveResult{}, err
		}
		if _, err := q.UpsertDocumentPage(ctx, UpsertDocumentPageParams{
			ID:           maps.page[pg.ID],
			CourseID:     newCourseID,
			Title:        pg.Title,
			DisplayOrder: pg.DisplayOrder,
			Presentation: remapped,
		}); err != nil {
			return SaveResult{}, err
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
		if _, err := q.UpsertDocumentBlock(ctx, UpsertDocumentBlockParams{
			ID:           maps.block[b.ID],
			PageID:       maps.page[b.PageID],
			ContentID:    contentID,
			QuestionID:   questionID,
			DisplayOrder: b.DisplayOrder,
			Required:     b.Required,
			CourseID:     newCourseID,
		}); err != nil {
			return SaveResult{}, err
		}
	}

	parts, err := readParts(ctx, q, newCourseID)
	if err != nil {
		return SaveResult{}, err
	}
	status, body, err := finalize(parts, hadCorrectAnswers)
	if err != nil {
		return SaveResult{}, err
	}
	if err := completeRecord(ctx, q, recordID, status, body); err != nil {
		return SaveResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return SaveResult{}, err
	}
	return SaveResult{Status: int(status), Body: body}, nil
}

// SetStatus runs validate against the in-transaction snapshot, then transitions
// status under an optimistic revision lock so both commit together.
func (s *Store) SetStatus(ctx context.Context, courseID uuid.UUID, expectedRevision int64, recordID uuid.UUID, target CourseStatus, validate func(documentParts) ([]warning, error), finalize func(Course, []warning) (int32, []byte, error)) (SaveResult, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return SaveResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.queries.WithTx(tx)

	parts, err := readParts(ctx, q, courseID)
	if err != nil {
		return SaveResult{}, err
	}
	if len(parts.header.Presentation) == 0 {
		return SaveResult{}, ErrUnsupportedVersion
	}

	warnings, err := validate(parts)
	if err != nil {
		return SaveResult{}, err
	}

	newRevision, err := q.SetCourseStatus(ctx, SetCourseStatusParams{
		ID:       courseID,
		Revision: expectedRevision,
		Status:   target,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SaveResult{}, ErrRevisionConflict
		}
		return SaveResult{}, err
	}

	header := parts.header
	header.Status = target
	header.Revision = newRevision
	status, body, err := finalize(header, warnings)
	if err != nil {
		return SaveResult{}, err
	}
	if err := completeRecord(ctx, q, recordID, status, body); err != nil {
		return SaveResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return SaveResult{}, err
	}
	return SaveResult{Status: int(status), Body: body}, nil
}

// NativeV2Presentation reports whether a course has a persisted v2 presentation (vs legacy).
func (s *Store) NativeV2Presentation(ctx context.Context, courseID uuid.UUID) (bool, error) {
	header, err := s.CourseDocumentHeader(ctx, courseID)
	if err != nil {
		return false, err
	}
	return len(header.Presentation) > 0, nil
}

// copyQuestions duplicates each source question + options under fresh ids (filling
// questionMap) and reports whether any had a correct answer (not copied).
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

// verifyResources rejects blocks whose resourceId is missing or the wrong content type.
func verifyResources(ctx context.Context, q *Queries, recordID uuid.UUID, doc normalizedDoc) error {
	if err := checkContentType(ctx, q, recordID, doc.textResourceIDs, "TEXT"); err != nil {
		return err
	}
	if err := checkContentType(ctx, q, recordID, doc.mediaResource, "MEDIA"); err != nil {
		return err
	}
	ids := make([]uuid.UUID, 0, len(doc.questionTypes))
	for id := range doc.questionTypes {
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil
	}
	locked, err := q.LockDocumentQuestions(ctx, ids)
	if err != nil {
		return err
	}
	if len(locked) != len(ids) {
		return fmt.Errorf("%w: one or more question resources do not exist", ErrInvalidReference)
	}
	for _, question := range locked {
		if doc.questionTypes[question.ID] != question.Type {
			return fmt.Errorf("%w: input does not match question %s", ErrInvalidInputType, question.ID)
		}
	}
	return nil
}

func checkContentType(ctx context.Context, q *Queries, recordID uuid.UUID, raw []uuid.UUID, kind string) error {
	ids := dedupeUUIDs(raw)
	if len(ids) == 0 {
		return nil
	}
	n, err := q.CountContentsByIDsAndType(ctx, CountContentsByIDsAndTypeParams{Ids: ids, Kind: kind, RecordID: recordID})
	if err != nil {
		return err
	}
	if int(n) != len(ids) {
		return fmt.Errorf("%w: one or more %s resources do not exist", ErrInvalidReference, kind)
	}
	return nil
}

func (s *Store) snapshot(ctx context.Context, courseID uuid.UUID) (documentParts, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return documentParts{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY"); err != nil {
		return documentParts{}, err
	}
	return readParts(ctx, s.queries.WithTx(tx), courseID)
}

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
	usage, err := q.DocumentUsage(ctx, courseID)
	if err != nil {
		return documentParts{}, err
	}
	media, err := documentMedia(ctx, q, contents)
	if err != nil {
		return documentParts{}, err
	}
	return documentParts{
		usage:    usage,
		media:    media,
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
