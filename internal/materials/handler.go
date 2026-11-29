package materials

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"sciedu-backend/internal/auth"

	handlerutil "github.com/NYCU-SDC/summer/pkg/handler"
	logutil "github.com/NYCU-SDC/summer/pkg/log"
	middlewareutil "github.com/NYCU-SDC/summer/pkg/middleware"
	problemutil "github.com/NYCU-SDC/summer/pkg/problem"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// maxSaveBodyBytes caps the save request body read into memory, a little above
// the 5 MiB document limit to leave room for the envelope.
const maxSaveBodyBytes = 6 * 1024 * 1024

type HandlerService interface {
	ReadDocument(ctx context.Context, courseID uuid.UUID) (EditorDocument, error)
	SaveDocument(ctx context.Context, in SaveInput) (SaveResult, error)
	CopyDocument(ctx context.Context, in CopyInput) (SaveResult, error)
}

type Handler struct {
	service       HandlerService
	logger        *zap.Logger
	problemWriter *problemutil.HttpWriter
}

func NewHandler(service HandlerService, logger *zap.Logger) *Handler {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Handler{
		service:       service,
		logger:        logger,
		problemWriter: problemutil.NewWithMapping(materialsProblemMapping),
	}
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux, middlewares *middlewareutil.Set, authorizer *auth.Authorizer) {
	managementAccess := middlewares.Append(authorizer.RequireAnyRole(auth.EXPERIMENTER, auth.ADMIN))
	handle := func(pattern string, set *middlewareutil.Set, fn http.HandlerFunc) {
		mux.HandleFunc(pattern, set.HandlerFunc(fn))
	}

	handle("GET /api/courses/{id}/editor", managementAccess, h.ReadEditor)
	handle("PUT /api/courses/{id}/editor", managementAccess, h.SaveEditor)
	handle("POST /api/courses/{id}/copies", managementAccess, h.CopyCourse)
}

// ReadEditor returns a complete EditorDocument snapshot for a native v2 course.
func (h *Handler) ReadEditor(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	id, err := handlerutil.ParseUUID(r.PathValue("id"))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	doc, err := h.service.ReadDocument(ctx, id)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	handlerutil.WriteJSONResponse(w, http.StatusOK, doc)
}

// SaveEditor atomically replaces the whole course document under an optimistic
// revision lock, with Idempotency-Key replay.
func (h *Handler) SaveEditor(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	id, err := handlerutil.ParseUUID(r.PathValue("id"))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	actorID, ok := auth.UserIDFromContext(ctx)
	if !ok {
		h.problemWriter.WriteError(ctx, w, fmt.Errorf("%w: missing authenticated actor", ErrInvalidInput), logger)
		return
	}
	key, err := handlerutil.ParseUUID(r.Header.Get("Idempotency-Key"))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, fmt.Errorf("%w: a valid Idempotency-Key header is required", ErrInvalidInput), logger)
		return
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, maxSaveBodyBytes+1))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, fmt.Errorf("%w: cannot read request body", ErrInvalidInput), logger)
		return
	}
	if len(raw) > maxSaveBodyBytes {
		h.problemWriter.WriteError(ctx, w, ErrDocumentTooLarge, logger)
		return
	}

	var req saveRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		h.problemWriter.WriteError(ctx, w, fmt.Errorf("%w: malformed request body", ErrInvalidInput), logger)
		return
	}

	result, err := h.service.SaveDocument(ctx, SaveInput{
		CourseID:       id,
		ActorID:        actorID,
		Method:         r.Method,
		Path:           r.URL.Path,
		IdempotencyKey: key,
		RawBody:        raw,
		Request:        req,
	})
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(result.Status)
	if _, err := w.Write(result.Body); err != nil {
		logger.Warn("failed to write save response body")
	}
}

// CopyCourse copies a course into a new independent DRAFT, with Idempotency-Key
// replay. Returns 201 with the new EditorDocument.
func (h *Handler) CopyCourse(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	id, err := handlerutil.ParseUUID(r.PathValue("id"))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	actorID, ok := auth.UserIDFromContext(ctx)
	if !ok {
		h.problemWriter.WriteError(ctx, w, fmt.Errorf("%w: missing authenticated actor", ErrInvalidInput), logger)
		return
	}
	key, err := handlerutil.ParseUUID(r.Header.Get("Idempotency-Key"))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, fmt.Errorf("%w: a valid Idempotency-Key header is required", ErrInvalidInput), logger)
		return
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, maxSaveBodyBytes+1))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, fmt.Errorf("%w: cannot read request body", ErrInvalidInput), logger)
		return
	}
	var req copyRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		h.problemWriter.WriteError(ctx, w, fmt.Errorf("%w: malformed request body", ErrInvalidInput), logger)
		return
	}

	result, err := h.service.CopyDocument(ctx, CopyInput{
		SourceID:       id,
		ActorID:        actorID,
		Method:         r.Method,
		Path:           r.URL.Path,
		IdempotencyKey: key,
		RawBody:        raw,
		Request:        req,
	})
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(result.Status)
	if _, err := w.Write(result.Body); err != nil {
		logger.Warn("failed to write copy response body")
	}
}

// ProblemMapping exposes the materials problem mapping so other packages (e.g.
// the course status handler) can render v2 business errors consistently.
func ProblemMapping(err error) problemutil.Problem {
	return materialsProblemMapping(err)
}

func materialsProblemMapping(err error) problemutil.Problem {
	urn := func(status int, title, kind, detail string) problemutil.Problem {
		return problemutil.Problem{Title: title, Status: status, Type: kind, Detail: detail}
	}
	switch {
	case errors.Is(err, ErrNotImplemented):
		return urn(http.StatusNotImplemented, "Not Implemented",
			"https://developer.mozilla.org/en-US/docs/Web/HTTP/Status/501", err.Error())
	case errors.Is(err, ErrInvalidInput):
		return problemutil.NewValidateProblem(err.Error())
	case errors.Is(err, ErrNotFound):
		return urn(http.StatusNotFound, "Not Found",
			"https://developer.mozilla.org/en-US/docs/Web/HTTP/Status/404", err.Error())

	case errors.Is(err, ErrRevisionConflict):
		return urn(http.StatusConflict, "Revision Conflict", "urn:sciedu:problem:REVISION_CONFLICT", err.Error())
	case errors.Is(err, ErrCourseNotEditable):
		return urn(http.StatusConflict, "Course Not Editable", "urn:sciedu:problem:COURSE_NOT_EDITABLE", err.Error())
	case errors.Is(err, ErrEditorDocumentRequired):
		return urn(http.StatusConflict, "Editor Document Required", "urn:sciedu:problem:EDITOR_DOCUMENT_REQUIRED", err.Error())
	case errors.Is(err, ErrIdempotencyKeyReused):
		return urn(http.StatusConflict, "Idempotency Key Reused", "urn:sciedu:problem:IDEMPOTENCY_KEY_REUSED", err.Error())
	case errors.Is(err, ErrRequestInProgress):
		return urn(http.StatusConflict, "Request In Progress", "urn:sciedu:problem:REQUEST_IN_PROGRESS", err.Error())
	case errors.Is(err, ErrCodeConflict):
		return urn(http.StatusConflict, "Conflict",
			"https://developer.mozilla.org/en-US/docs/Web/HTTP/Status/409", err.Error())

	case errors.Is(err, ErrDocumentTooLarge):
		return urn(http.StatusRequestEntityTooLarge, "Document Too Large", "urn:sciedu:problem:DOCUMENT_TOO_LARGE", err.Error())
	case errors.Is(err, ErrMediaTooLarge):
		return urn(http.StatusRequestEntityTooLarge, "Media Too Large", "urn:sciedu:problem:MEDIA_TOO_LARGE", err.Error())

	case errors.Is(err, ErrInvalidPresentation):
		return urn(http.StatusUnprocessableEntity, "Invalid Presentation", "urn:sciedu:problem:INVALID_PRESENTATION", err.Error())
	case errors.Is(err, ErrInvalidReference):
		return urn(http.StatusUnprocessableEntity, "Invalid Reference", "urn:sciedu:problem:INVALID_REFERENCE", err.Error())
	case errors.Is(err, ErrUnsupportedVersion):
		return urn(http.StatusUnprocessableEntity, "Unsupported Version", "urn:sciedu:problem:UNSUPPORTED_VERSION", err.Error())
	case errors.Is(err, ErrInvalidTemplate):
		return urn(http.StatusUnprocessableEntity, "Invalid Template", "urn:sciedu:problem:INVALID_TEMPLATE", err.Error())
	case errors.Is(err, ErrInvalidInputType):
		return urn(http.StatusUnprocessableEntity, "Invalid Input Type", "urn:sciedu:problem:INVALID_INPUT_TYPE", err.Error())
	case errors.Is(err, ErrPresetNotAvailable):
		return urn(http.StatusUnprocessableEntity, "Preset Not Available", "urn:sciedu:problem:PRESET_NOT_AVAILABLE", err.Error())

	case errors.Is(err, ErrPresetCatalogUnavailable):
		return urn(http.StatusServiceUnavailable, "Preset Catalog Unavailable", "urn:sciedu:problem:PRESET_CATALOG_UNAVAILABLE", err.Error())
	}
	return problemutil.Problem{}
}
