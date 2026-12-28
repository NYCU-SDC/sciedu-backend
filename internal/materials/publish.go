package materials

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// Publication whitelists.
var (
	supportedProfiles = map[string]struct{}{
		"general": {}, "sciarg": {}, "ccm": {},
	}
	supportedSimulations = map[string]struct{}{
		"dark-room-v1": {}, "ccm-heart-v1": {}, "ccm-marrow-v1": {},
	}
)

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

// CourseWriteResult body for the status endpoint.
type courseWriteResult struct {
	ID           uuid.UUID       `json:"id"`
	Code         string          `json:"code"`
	Title        string          `json:"title"`
	Description  *string         `json:"description,omitempty"`
	Status       string          `json:"status"`
	Revision     int64           `json:"revision"`
	Presentation json.RawMessage `json:"presentation"`
	Preset       PresetState     `json:"preset"`
	Warnings     []warning       `json:"warnings,omitempty"`
	CreatedAt    time.Time       `json:"createdAt"`
	UpdatedAt    time.Time       `json:"updatedAt"`
}

// IsNativeV2 lets the status handler route v2 vs legacy (ErrNotFound if missing).
func (s *Service) IsNativeV2(ctx context.Context, courseID uuid.UUID) (bool, error) {
	return s.store.NativeV2Presentation(ctx, courseID)
}

// SetStatus applies a v2 status transition with Idempotency-Key replay;
// publishing runs the completeness gate in the same transaction.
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

	// Resolve the management projection before locking the course. The
	// transaction rechecks the revision before using this catalog snapshot.
	current, err := s.store.CourseDocumentHeader(ctx, in.CourseID)
	if err != nil {
		return SaveResult{}, err
	}
	if current.Revision != in.ExpectedRevision {
		return SaveResult{}, ErrRevisionConflict
	}
	preset := buildPresetState(current.PresetSelection, current.PresetID)
	preset.Availability = s.presetAvailability(ctx, preset.Selection, preset.PresetID)
	validate := func(parts documentParts) ([]warning, error) {
		if target != CourseStatusPUBLISHED {
			return nil, nil // only publishing runs the completeness gate
		}
		if err := validateStoredDocument(parts); err != nil {
			return nil, err
		}
		checks, err := validatePublish(parts)
		return append(checks, presetWarnings(preset.Availability)...), err
	}

	return s.store.SetStatus(ctx, in.CourseID, in.ExpectedRevision, recordID, target, validate, func(header Course, warnings []warning) (int32, []byte, error) {
		result := courseWriteResult{
			ID:           header.ID,
			Presentation: header.Presentation,
			Preset:       preset,
			Code:         header.Code,
			Title:        header.Title,
			Status:       string(header.Status),
			Revision:     header.Revision,
			Warnings:     warnings,
			CreatedAt:    header.CreatedAt.Time,
			UpdatedAt:    header.UpdatedAt.Time,
		}
		if header.Description.Valid {
			result.Description = &header.Description.String
		}
		body, err := json.Marshal(result)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, body, nil
	})
}

func validTargetStatus(s CourseStatus) bool {
	switch s {
	case CourseStatusDRAFT, CourseStatusPUBLISHED, CourseStatusARCHIVED:
		return true
	}
	return false
}

// validatePublish is the publication gate: assembleable document, >=1 page,
// visible content per page, supported profile, whitelisted simulations, and a
// SELECTED preset whenever any page enables chat.
func validatePublish(parts documentParts) ([]warning, error) {
	// Re-validates references, resource hydration and native-v2-ness.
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
