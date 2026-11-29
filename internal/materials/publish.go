package materials

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// supported course profiles and simulation ids for publication (spec whitelists).
var (
	supportedProfiles = map[string]struct{}{
		"general": {}, "sciarg": {}, "ccm": {},
	}
	supportedSimulations = map[string]struct{}{
		"dark-room-v1": {}, "ccm-heart-v1": {}, "ccm-marrow-v1": {},
	}
)

// SetStatusInput carries the idempotency scope and the parsed v2 status request.
type SetStatusInput struct {
	CourseID         uuid.UUID
	ActorID          uuid.UUID
	Method           string
	Path             string
	IdempotencyKey   uuid.UUID
	TargetStatus     string
	ExpectedRevision int64
	RawBody          []byte
}

// courseWriteResult is the status endpoint's CourseWriteResult body: the course
// header plus the advanced revision and any non-fatal warnings.
type courseWriteResult struct {
	ID          uuid.UUID `json:"id"`
	Code        string    `json:"code"`
	Title       string    `json:"title"`
	Description *string   `json:"description,omitempty"`
	Status      string    `json:"status"`
	Revision    int64     `json:"revision"`
	Warnings    []warning `json:"warnings,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// IsNativeV2 reports whether the course has a persisted v2 presentation, so the
// status handler can route v2 vs legacy. ErrNotFound if the course is missing.
func (s *Service) IsNativeV2(ctx context.Context, courseID uuid.UUID) (bool, error) {
	return s.store.NativeV2Presentation(ctx, courseID)
}

// SetStatus validates and applies a v2 course status transition with
// Idempotency-Key replay. Publishing runs full document completeness checks in
// the same transaction as the status write; revision advances once.
func (s *Service) SetStatus(ctx context.Context, in SetStatusInput) (SaveResult, error) {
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

	result, err := s.runSetStatus(ctx, in, record.ID)
	if err != nil {
		if relErr := s.store.ReleaseIdempotencyKey(ctx, record.ID); relErr != nil {
			s.logger.Warn("failed to release idempotency claim after status error")
		}
		return SaveResult{}, err
	}
	return result, nil
}

func (s *Service) runSetStatus(ctx context.Context, in SetStatusInput, recordID uuid.UUID) (SaveResult, error) {
	target := CourseStatus(in.TargetStatus)
	if !validTargetStatus(target) {
		return SaveResult{}, fmt.Errorf("%w: status must be DRAFT, PUBLISHED or ARCHIVED", ErrInvalidInput)
	}

	validate := func(parts documentParts) ([]warning, error) {
		if target != CourseStatusPUBLISHED {
			// Non-publish transitions keep their status rules without a full
			// completeness check; the permanent lock is never lifted here.
			return nil, nil
		}
		return validatePublish(parts)
	}

	header, warnings, err := s.store.SetStatus(ctx, in.CourseID, in.ExpectedRevision, target, validate)
	if err != nil {
		return SaveResult{}, err
	}

	result := courseWriteResult{
		ID:        header.ID,
		Code:      header.Code,
		Title:     header.Title,
		Status:    string(header.Status),
		Revision:  header.Revision,
		Warnings:  warnings,
		CreatedAt: header.CreatedAt.Time,
		UpdatedAt: header.UpdatedAt.Time,
	}
	if header.Description.Valid {
		result.Description = &header.Description.String
	}

	body, err := json.Marshal(result)
	if err != nil {
		return SaveResult{}, err
	}
	if err := s.store.CompleteIdempotencyRecord(ctx, recordID, http.StatusOK, body); err != nil {
		return SaveResult{}, err
	}
	return SaveResult{Status: http.StatusOK, Body: body}, nil
}

func validTargetStatus(s CourseStatus) bool {
	switch s {
	case CourseStatusDRAFT, CourseStatusPUBLISHED, CourseStatusARCHIVED:
		return true
	}
	return false
}

// validatePublish enforces the publication gate on a same-transaction snapshot:
// a complete, assembleable document with at least one page, visible content on
// every page, a supported profile, whitelisted simulations, and a SELECTED
// preset whenever any page enables chat. It returns warnings (never fatal) for
// preset conditions that still allow publication.
func validatePublish(parts documentParts) ([]warning, error) {
	// assembleDocument re-validates references and resource hydration (complete
	// nodes/questions/references, accessible resources) and native-v2-ness.
	if _, err := assembleDocument(parts); err != nil {
		return nil, err
	}

	if len(parts.pages) == 0 {
		return nil, fmt.Errorf("%w: a course must have at least one page to publish", ErrInvalidPresentation)
	}

	var course coursePresLite
	if err := json.Unmarshal(parts.header.Presentation, &course); err != nil {
		return nil, fmt.Errorf("%w: course presentation: %v", ErrInvalidPresentation, err)
	}
	if _, ok := supportedProfiles[course.Profile]; !ok {
		return nil, fmt.Errorf("%w: unsupported profile %q", ErrInvalidPresentation, course.Profile)
	}

	anyChatEnabled := false
	for _, pg := range parts.pages {
		var pres pagePublishLite
		if err := json.Unmarshal(pg.Presentation, &pres); err != nil {
			return nil, fmt.Errorf("%w: page %s presentation: %v", ErrInvalidPresentation, pg.ID, err)
		}
		if len(pres.Nodes) == 0 {
			return nil, fmt.Errorf("%w: page %s has no visible content", ErrInvalidPresentation, pg.ID)
		}
		if err := checkSimulations(pres.Nodes, pg.ID); err != nil {
			return nil, err
		}
		if pres.ChatEnabled {
			anyChatEnabled = true
		}
	}

	if anyChatEnabled && parts.header.PresetSelection != "SELECTED" {
		return nil, fmt.Errorf("%w: a chat-enabled course must have a selected preset", ErrPresetNotAvailable)
	}

	return nil, nil
}

func checkSimulations(nodes []pageNodeLite, pageID uuid.UUID) error {
	for _, n := range nodes {
		if n.Kind == "simulation" {
			if _, ok := supportedSimulations[n.SimulationID]; !ok {
				return fmt.Errorf("%w: unsupported simulation %q on page %s", ErrInvalidReference, n.SimulationID, pageID)
			}
		}
		if err := checkSimulations(n.Children, pageID); err != nil {
			return err
		}
	}
	return nil
}

type coursePresLite struct {
	Profile string `json:"profile"`
}

type pagePublishLite struct {
	ChatEnabled bool           `json:"chatEnabled"`
	Nodes       []pageNodeLite `json:"nodes"`
}
