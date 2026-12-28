package materials

import "errors"

// Sentinel errors for the v2 course-document editor. Each maps to a stable
// urn:sciedu:problem:<kind> business type in the handler's problem mapping.
var (
	ErrNotImplemented = errors.New("not implemented")

	// 409
	ErrRevisionConflict       = errors.New("revision conflict")
	ErrCourseNotEditable      = errors.New("course not editable")
	ErrEditorDocumentRequired = errors.New("editor document required")
	ErrIdempotencyKeyReused   = errors.New("idempotency key reused")
	ErrRequestInProgress      = errors.New("request in progress")
	ErrCodeConflict           = errors.New("course code already in use")

	// 413
	ErrDocumentTooLarge = errors.New("document too large")
	ErrMediaTooLarge    = errors.New("media too large")

	// 422
	ErrInvalidPresentation = errors.New("invalid presentation")
	ErrInvalidReference    = errors.New("invalid reference")
	ErrUnsupportedVersion  = errors.New("unsupported version")
	ErrInvalidTemplate     = errors.New("invalid template")
	ErrInvalidInputType    = errors.New("invalid input type")
	ErrPresetNotAvailable  = errors.New("preset not available")

	// 503
	ErrPresetCatalogUnavailable = errors.New("preset catalog unavailable")

	// generic
	ErrNotFound     = errors.New("course not found")
	ErrInvalidInput = errors.New("invalid input")
)
