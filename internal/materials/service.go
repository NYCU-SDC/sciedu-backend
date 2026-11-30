package materials

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Service holds the business logic for the v2 course document: editor read/save
// (atomic document replace with optimistic revision + idempotency), copy into an
// independent draft, and the editability protection lock. Phase 0 is a stub; the
// orchestration lands across Phases 2-6.
type Service struct {
	store   *Store
	catalog PresetCatalog
	logger  *zap.Logger
}

func NewService(store *Store, logger *zap.Logger) *Service {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Service{store: store, catalog: unreachablePresetCatalog{}, logger: logger}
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

	doc, err := assembleDocument(documentParts{
		header:   header,
		pages:    pages,
		blocks:   blocks,
		contents: contents,
		question: questions,
		options:  options,
	})
	if err != nil {
		return EditorDocument{}, err
	}
	s.applyPresetAvailability(ctx, &doc)
	return doc, nil
}

// applyPresetAvailability resolves a SELECTED preset's availability against the
// catalog: AVAILABLE when present, REMOVED when absent, UNKNOWN when the catalog
// cannot be reached. It never changes the persisted selection.
func (s *Service) applyPresetAvailability(ctx context.Context, doc *EditorDocument) {
	if doc.Preset.Selection != "SELECTED" || doc.Preset.PresetID == nil {
		return
	}
	availability := "UNKNOWN"
	if available, err := s.catalog.Lookup(ctx, *doc.Preset.PresetID); err == nil {
		if available {
			availability = "AVAILABLE"
		} else {
			availability = "REMOVED"
		}
	}
	doc.Preset.Availability = &availability
}

// SaveInput carries everything SaveDocument needs to replay idempotently and
// write atomically: the idempotency scope (actor + method + path + key), the
// raw body (for the replay fingerprint) and the parsed request.
type SaveInput struct {
	CourseID       uuid.UUID
	ActorID        uuid.UUID
	Method         string
	Path           string
	IdempotencyKey uuid.UUID
	RawBody        []byte
	Request        saveRequest
}

// SaveResult is the HTTP outcome: either a freshly committed save or a replayed
// response from a previously completed same-key request.
type SaveResult struct {
	Status int
	Body   []byte
}

// SaveDocument atomically replaces a course document. It claims the idempotency
// key (replaying a completed response, or rejecting a reused/in-flight key),
// enforces editability, validates the whole payload, writes the snapshot under
// an optimistic revision lock, then records the response for future replays.
func (s *Service) SaveDocument(ctx context.Context, in SaveInput) (SaveResult, error) {
	fingerprint := fingerprintBody(in.RawBody)

	record, claimed, err := s.store.ClaimIdempotencyKey(ctx, InsertIdempotencyRecordParams{
		ActorID:            in.ActorID,
		Method:             in.Method,
		Path:               in.Path,
		IdempotencyKey:     in.IdempotencyKey,
		RequestFingerprint: fingerprint,
	})
	if err != nil {
		return SaveResult{}, err
	}
	if !claimed {
		if record.RequestFingerprint != fingerprint {
			return SaveResult{}, ErrIdempotencyKeyReused
		}
		if record.Status == "COMPLETED" {
			return SaveResult{Status: int(record.ResponseStatus.Int32), Body: record.ResponseBody}, nil
		}
		return SaveResult{}, ErrRequestInProgress
	}

	result, err := s.runSave(ctx, in, record.ID)
	if err != nil {
		// Release the claim so the caller can retry with the same key.
		if relErr := s.store.ReleaseIdempotencyKey(ctx, record.ID); relErr != nil {
			s.logger.Warn("failed to release idempotency claim after save error")
		}
		return SaveResult{}, err
	}
	return result, nil
}

func (s *Service) runSave(ctx context.Context, in SaveInput, recordID uuid.UUID) (SaveResult, error) {
	header, err := s.store.CourseDocumentHeader(ctx, in.CourseID)
	if err != nil {
		return SaveResult{}, err
	}
	if editable, _ := projectEditability(header); !editable {
		return SaveResult{}, ErrCourseNotEditable
	}

	doc, err := validateAndNormalize(in.Request.Document, header)
	if err != nil {
		return SaveResult{}, err
	}
	if len(in.RawBody) > maxDocumentBytes {
		return SaveResult{}, ErrDocumentTooLarge
	}

	// Preset catalog gate runs before any write: a first/changed selection that
	// is missing (422) or unverifiable (503) must not persist the document.
	presetWarnings, err := s.checkPreset(ctx, doc)
	if err != nil {
		return SaveResult{}, err
	}

	parts, err := s.store.SaveDocument(ctx, in.CourseID, in.Request.ExpectedRevision, doc)
	if err != nil {
		return SaveResult{}, err
	}

	editorDoc, err := assembleDocument(parts)
	if err != nil {
		return SaveResult{}, err
	}
	editorDoc.Warnings = append(editorDoc.Warnings, presetWarnings...)
	s.applyPresetAvailability(ctx, &editorDoc)
	body, err := json.Marshal(editorDoc)
	if err != nil {
		return SaveResult{}, err
	}
	if err := s.store.CompleteIdempotencyRecord(ctx, recordID, http.StatusOK, body); err != nil {
		return SaveResult{}, err
	}
	return SaveResult{Status: http.StatusOK, Body: body}, nil
}

func fingerprintBody(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// CopyInput carries the idempotency scope plus the copy request for CopyDocument.
type CopyInput struct {
	SourceID       uuid.UUID
	ActorID        uuid.UUID
	Method         string
	Path           string
	IdempotencyKey uuid.UUID
	RawBody        []byte
	Request        copyRequest
}

// CopyDocument copies a source course into a new independent DRAFT, with
// Idempotency-Key replay. On success it returns 201 with the new document; a
// completed same-key request replays the original 201.
func (s *Service) CopyDocument(ctx context.Context, in CopyInput) (SaveResult, error) {
	fingerprint := fingerprintBody(in.RawBody)

	record, claimed, err := s.store.ClaimIdempotencyKey(ctx, InsertIdempotencyRecordParams{
		ActorID:            in.ActorID,
		Method:             in.Method,
		Path:               in.Path,
		IdempotencyKey:     in.IdempotencyKey,
		RequestFingerprint: fingerprint,
	})
	if err != nil {
		return SaveResult{}, err
	}
	if !claimed {
		if record.RequestFingerprint != fingerprint {
			return SaveResult{}, ErrIdempotencyKeyReused
		}
		if record.Status == "COMPLETED" {
			return SaveResult{Status: int(record.ResponseStatus.Int32), Body: record.ResponseBody}, nil
		}
		return SaveResult{}, ErrRequestInProgress
	}

	result, err := s.runCopy(ctx, in, record.ID)
	if err != nil {
		if relErr := s.store.ReleaseIdempotencyKey(ctx, record.ID); relErr != nil {
			s.logger.Warn("failed to release idempotency claim after copy error")
		}
		return SaveResult{}, err
	}
	return result, nil
}

func (s *Service) runCopy(ctx context.Context, in CopyInput, recordID uuid.UUID) (SaveResult, error) {
	if err := in.Request.validate(); err != nil {
		return SaveResult{}, err
	}

	newCourseID := uuid.New()
	parts, hadCorrectAnswers, err := s.store.CopyDocument(ctx, in.SourceID, newCourseID, in.Request)
	if err != nil {
		return SaveResult{}, err
	}

	doc, err := assembleDocument(parts)
	if err != nil {
		return SaveResult{}, err
	}
	if hadCorrectAnswers {
		doc.Warnings = append(doc.Warnings, warning{
			Code:    "CORRECT_ANSWER_NOT_COPIED",
			Message: "correct answers are not included in copied courses",
		})
	}
	s.applyPresetAvailability(ctx, &doc)

	body, err := json.Marshal(doc)
	if err != nil {
		return SaveResult{}, err
	}
	if err := s.store.CompleteIdempotencyRecord(ctx, recordID, http.StatusCreated, body); err != nil {
		return SaveResult{}, err
	}
	return SaveResult{Status: http.StatusCreated, Body: body}, nil
}
