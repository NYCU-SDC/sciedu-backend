package materials

import (
	"context"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Service holds the business logic for the v2 course document: editor read/save
// (atomic document replace with optimistic revision + idempotency), copy into an
// independent draft, and the editability protection lock. Phase 0 is a stub; the
// orchestration lands across Phases 2-6.
type Service struct {
	store  *Store
	logger *zap.Logger
}

func NewService(store *Store, logger *zap.Logger) *Service {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Service{store: store, logger: logger}
}

// ReadDocument builds the complete EditorDocument for a native v2 course from a
// set of store reads. Legacy courses (no stored presentation) surface as
// ErrUnsupportedVersion until projection is implemented.
func (s *Service) ReadDocument(ctx context.Context, courseID uuid.UUID) (EditorDocument, error) {
	header, err := s.store.CourseDocumentHeader(ctx, courseID)
	if err != nil {
		return EditorDocument{}, err
	}
	pages, err := s.store.PagesForDocument(ctx, courseID)
	if err != nil {
		return EditorDocument{}, err
	}
	blocks, err := s.store.BlocksForDocument(ctx, courseID)
	if err != nil {
		return EditorDocument{}, err
	}

	contentIDs, questionIDs := collectReferenceIDs(pages, blocks)
	contents, err := s.store.ContentsByIDs(ctx, contentIDs)
	if err != nil {
		return EditorDocument{}, err
	}
	questions, err := s.store.QuestionsByIDs(ctx, questionIDs)
	if err != nil {
		return EditorDocument{}, err
	}
	options, err := s.store.OptionsByQuestionIDs(ctx, questionIDs)
	if err != nil {
		return EditorDocument{}, err
	}

	return assembleDocument(documentParts{
		header:   header,
		pages:    pages,
		blocks:   blocks,
		contents: contents,
		question: questions,
		options:  options,
	})
}
