package materials

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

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

// ReadDocument builds the EditorDocument without migrating legacy rows.
func (s *Service) ReadDocument(ctx context.Context, courseID uuid.UUID) (EditorDocument, error) {
	parts, err := s.store.snapshot(ctx, courseID)
	if err != nil {
		return EditorDocument{}, err
	}
	if len(parts.header.Presentation) == 0 {
		if err := projectLegacy(&parts); err != nil {
			return EditorDocument{}, err
		}
	}
	doc, err := assembleDocument(parts)
	if err != nil {
		return EditorDocument{}, err
	}
	s.applyPresetAvailability(ctx, &doc)
	return doc, nil
}

// applyPresetAvailability resolves a SELECTED preset's availability from the
// catalog (AVAILABLE/REMOVED/UNKNOWN); it never changes the selection.
func (s *Service) applyPresetAvailability(ctx context.Context, doc *EditorDocument) {
	doc.Preset.Availability = s.presetAvailability(ctx, doc.Preset.Selection, doc.Preset.PresetID)
}

// presetAvailability looks the selected preset up in the catalog. It is resolved
// outside the save/copy transaction so the external call never holds the tx open.
func (s *Service) presetAvailability(ctx context.Context, selection string, presetID *string) *string {
	if selection != "SELECTED" || presetID == nil {
		return nil
	}
	availability := "UNKNOWN"
	if available, err := s.catalog.Lookup(ctx, *presetID); err == nil {
		if available {
			availability = "AVAILABLE"
		} else {
			availability = "REMOVED"
		}
	}
	return &availability
}

type SaveInput struct {
	CourseID       uuid.UUID
	ActorID        uuid.UUID
	Method         string
	Path           string
	IdempotencyKey uuid.UUID
	RawBody        []byte
	Request        saveRequest
}

// SaveResult is an HTTP status + body (a fresh result or an idempotent replay).
type SaveResult struct {
	Status int
	Body   []byte
}

// SaveDocument atomically replaces a course document with Idempotency-Key replay.
func (s *Service) SaveDocument(ctx context.Context, in SaveInput) (SaveResult, error) {
	fingerprint := fingerprintBody(in.RawBody)

	record, claimed, err := s.store.ClaimIdempotencyKey(ctx, InsertIdempotencyRecordParams{
		ActorID:            in.ActorID,
		Method:             in.Method,
		Path:               in.Path,
		IdempotencyKey:     in.IdempotencyKey,
		RequestFingerprint: fingerprint,
		PendingContentIds:  pendingContentIDs(in.Request.Document),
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
		// Release the claim so the key can be retried.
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
	if header.UsageState != CourseUsageStateNEVERUSED {
		return SaveResult{}, ErrCourseNotEditable
	}
	if header.Revision != in.Request.ExpectedRevision {
		return SaveResult{}, ErrRevisionConflict
	}
	if err := validatePresentations(in.Request.Document); err != nil {
		return SaveResult{}, err
	}
	doc, err := validateAndNormalize(in.Request.Document, header)
	if err != nil {
		return SaveResult{}, err
	}
	if len(in.RawBody) > maxDocumentBytes {
		return SaveResult{}, ErrDocumentTooLarge
	}

	// Gate before any write: a missing (422) / unverifiable (503) preset must not persist.
	presetWarnings, err := s.checkPreset(ctx, doc)
	if err != nil {
		return SaveResult{}, err
	}
	availability := "AVAILABLE"
	if len(presetWarnings) > 0 {
		availability = "REMOVED"
		if presetWarnings[0].Code == "PRESET_AVAILABILITY_UNKNOWN" {
			availability = "UNKNOWN"
		}
	}

	return s.store.SaveDocument(ctx, in.CourseID, in.Request.ExpectedRevision, recordID, doc, func(parts documentParts) (int32, []byte, error) {
		if parts.header.Status == CourseStatusPUBLISHED {
			if _, err := validatePublish(parts); err != nil {
				return 0, nil, err
			}
		}
		editorDoc, err := assembleDocument(parts)
		if err != nil {
			return 0, nil, err
		}
		editorDoc.Warnings = append(editorDoc.Warnings, presetWarnings...)
		if editorDoc.Preset.Selection == "SELECTED" && editorDoc.Preset.PresetID != nil {
			editorDoc.Preset.Availability = &availability
		}
		body, err := json.Marshal(editorDoc)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, body, nil
	})
}

func fingerprintBody(body []byte) string {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if json.Valid(body) && decoder.Decode(&value) == nil {
		if canonical, err := json.Marshal(value); err == nil {
			body = canonical
		}
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

type CopyInput struct {
	SourceID       uuid.UUID
	ActorID        uuid.UUID
	Method         string
	Path           string
	IdempotencyKey uuid.UUID
	RawBody        []byte
	Request        copyRequest
}

// CopyDocument copies a course into a new DRAFT (201) with Idempotency-Key replay.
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

	// Resolve the inherited preset's availability outside the copy transaction.
	source, err := s.store.CourseDocumentHeader(ctx, in.SourceID)
	if err != nil {
		return SaveResult{}, err
	}
	availability := s.presetAvailability(ctx, source.PresetSelection, pgTextPtr(source.PresetID))

	newCourseID := uuid.New()
	return s.store.CopyDocument(ctx, in.SourceID, newCourseID, recordID, in.Request, func(parts documentParts, hadCorrectAnswers bool) (int32, []byte, error) {
		doc, err := assembleDocument(parts)
		if err != nil {
			return 0, nil, err
		}
		if hadCorrectAnswers {
			doc.Warnings = append(doc.Warnings, warning{
				Code:    "CORRECT_ANSWER_NOT_COPIED",
				Message: "correct answers are not included in copied courses",
			})
		}
		if doc.Preset.Selection == "SELECTED" && doc.Preset.PresetID != nil {
			doc.Preset.Availability = availability
		}
		body, err := json.Marshal(doc)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusCreated, body, nil
	})
}
