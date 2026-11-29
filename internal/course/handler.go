package course

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"sciedu-backend/internal/auth"
	"sciedu-backend/internal/materials"

	databaseutil "github.com/NYCU-SDC/summer/pkg/database"
	handlerutil "github.com/NYCU-SDC/summer/pkg/handler"
	logutil "github.com/NYCU-SDC/summer/pkg/log"
	middlewareutil "github.com/NYCU-SDC/summer/pkg/middleware"
	problemutil "github.com/NYCU-SDC/summer/pkg/problem"
	"github.com/go-playground/validator/v10"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// maxStatusBodyBytes caps the status request body; it is a tiny JSON object.
const maxStatusBodyBytes = 64 * 1024

// StatusPublisher handles v2 course status writes (publishing validation,
// optimistic revision lock, Idempotency-Key replay). Implemented by
// materials.Service. A nil publisher means only the legacy path is served.
type StatusPublisher interface {
	IsNativeV2(ctx context.Context, courseID uuid.UUID) (bool, error)
	SetStatus(ctx context.Context, in materials.SetStatusInput) (materials.SaveResult, error)
}

const (
	defaultPage           int32 = 1
	defaultPageSize       int32 = 20
	maxPageSize           int32 = 100
	maxCourseSearchLength       = 200
)

type Handler struct {
	service       *Service
	publisher     StatusPublisher
	logger        *zap.Logger
	problemWriter *problemutil.HttpWriter
	v2Writer      *problemutil.HttpWriter
	validator     *validator.Validate
}

type courseResponse struct {
	ID          uuid.UUID    `json:"id"`
	Code        string       `json:"code"`
	Title       string       `json:"title"`
	Description *string      `json:"description,omitempty"`
	Status      CourseStatus `json:"status"`
	CreatedAt   time.Time    `json:"createdAt"`
	UpdatedAt   time.Time    `json:"updatedAt"`
}

type paginatedCoursesResponse struct {
	Items       []courseResponse `json:"items"`
	TotalPages  int32            `json:"totalPages"`
	TotalItems  int32            `json:"totalItems"`
	CurrentPage int32            `json:"currentPage"`
	PageSize    int32            `json:"pageSize"`
	HasNextPage bool             `json:"hasNextPage"`
}

type createCourseRequest struct {
	Code        string  `json:"code" validate:"required,min=1,max=100"`
	Title       string  `json:"title" validate:"required,min=1,max=200"`
	Description *string `json:"description,omitempty" validate:"omitempty,max=4000"`
}

type updateCourseRequest struct {
	Code        string  `json:"code" validate:"required,min=1,max=100"`
	Title       string  `json:"title" validate:"required,min=1,max=200"`
	Description *string `json:"description,omitempty" validate:"omitempty,max=4000"`
}

type updateCourseStatusRequest struct {
	Status           CourseStatus `json:"status" validate:"required,oneof=DRAFT PUBLISHED ARCHIVED"`
	ExpectedRevision *int64       `json:"expectedRevision,omitempty"`
}

func NewHandler(service *Service, publisher StatusPublisher, logger *zap.Logger) *Handler {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Handler{
		service:   service,
		publisher: publisher,
		logger:    logger,
		v2Writer:  problemutil.NewWithMapping(materials.ProblemMapping),
		problemWriter: problemutil.NewWithMapping(func(err error) problemutil.Problem {
			var syntaxErr *json.SyntaxError
			var typeErr *json.UnmarshalTypeError
			switch {
			case errors.Is(err, errInvalidCoursePayload), errors.Is(err, io.EOF), errors.As(err, &syntaxErr), errors.As(err, &typeErr):
				return problemutil.NewValidateProblem(err.Error())
			case errors.Is(err, ErrEditorDocumentRequired):
				return problemutil.Problem{
					Title:  "Editor Document Required",
					Status: http.StatusConflict,
					Type:   "urn:sciedu:problem:EDITOR_DOCUMENT_REQUIRED",
					Detail: "this course uses the v2 document model; edit it through the editor",
				}
			case errors.Is(err, databaseutil.ErrUniqueViolation):
				return problemutil.Problem{
					Title:  "Conflict",
					Status: http.StatusConflict,
					Type:   "https://developer.mozilla.org/en-US/docs/Web/HTTP/Status/409",
					Detail: err.Error(),
				}
			}
			return problemutil.Problem{}
		}),
		validator: validator.New(),
	}
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux, middlewares *middlewareutil.Set, authorizer *auth.Authorizer) {
	managementOnly := middlewares.Append(authorizer.RequireAnyRole(auth.EXPERIMENTER, auth.ADMIN))
	handle := func(pattern string, set *middlewareutil.Set, fn http.HandlerFunc) {
		if set != nil {
			fn = set.HandlerFunc(fn)
		}
		mux.HandleFunc(pattern, fn)
	}

	handle("GET /api/courses", managementOnly, h.List)
	handle("POST /api/courses", managementOnly, h.Create)
	handle("GET /api/courses/{id}", middlewares, h.Get)
	handle("PUT /api/courses/{id}", managementOnly, h.Update)
	handle("PUT /api/courses/{id}/status", managementOnly, h.UpdateStatus)
}

func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	input, err := parseListInput(r)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	page, err := h.service.List(ctx, input)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	items := make([]courseResponse, 0, len(page.Items))
	for _, item := range page.Items {
		items = append(items, courseResponse(item))
	}
	handlerutil.WriteJSONResponse(w, http.StatusOK, paginatedCoursesResponse{
		Items:       items,
		TotalPages:  page.TotalPages,
		TotalItems:  page.TotalItems,
		CurrentPage: page.CurrentPage,
		PageSize:    page.PageSize,
		HasNextPage: page.HasNextPage,
	})
}

func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	var request createCourseRequest
	if err := handlerutil.ParseAndValidateRequestBody(ctx, h.validator, r, &request); err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	record, err := h.service.Create(ctx, CreateParams(request))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	handlerutil.WriteJSONResponse(w, http.StatusCreated, courseResponse(record))
}

func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)
	actorID, ok := auth.UserIDFromContext(ctx)
	if !ok {
		h.problemWriter.WriteError(ctx, w, handlerutil.ErrUnauthorized, logger)
		return
	}

	id, err := handlerutil.ParseUUID(r.PathValue("id"))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	record, err := h.service.ByIDForActor(ctx, actorID, id)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	handlerutil.WriteJSONResponse(w, http.StatusOK, courseResponse(record))
}

func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	id, err := handlerutil.ParseUUID(r.PathValue("id"))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	var request updateCourseRequest
	if err := handlerutil.ParseAndValidateRequestBody(ctx, h.validator, r, &request); err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	record, err := h.service.Update(ctx, UpdateParams{
		ID: id, Code: request.Code, Title: request.Title, Description: request.Description,
	})
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	handlerutil.WriteJSONResponse(w, http.StatusOK, courseResponse(record))
}

func (h *Handler) UpdateStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	id, err := handlerutil.ParseUUID(r.PathValue("id"))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	// Read the raw body once so the v2 path can fingerprint it for idempotency,
	// then feed an identical copy to the shared parse/validate.
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxStatusBodyBytes))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, fmt.Errorf("%w: cannot read request body", errInvalidCoursePayload), logger)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	var request updateCourseStatusRequest
	if err := handlerutil.ParseAndValidateRequestBody(ctx, h.validator, r, &request); err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	// Native v2 courses go through the full publishing/idempotency flow; legacy
	// courses keep their existing status behaviour.
	if h.publisher != nil {
		isV2, err := h.publisher.IsNativeV2(ctx, id)
		if err != nil {
			h.v2Writer.WriteError(ctx, w, err, logger)
			return
		}
		if isV2 {
			h.updateStatusV2(ctx, w, r, id, request, raw, logger)
			return
		}
	}

	record, err := h.service.UpdateStatus(ctx, id, request.Status)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	handlerutil.WriteJSONResponse(w, http.StatusOK, courseResponse(record))
}

// updateStatusV2 applies a native-v2 status transition: it requires an
// authenticated actor, an Idempotency-Key and expectedRevision, then delegates
// validation + the revision-locked write to the materials publisher.
func (h *Handler) updateStatusV2(ctx context.Context, w http.ResponseWriter, r *http.Request, id uuid.UUID, request updateCourseStatusRequest, raw []byte, logger *zap.Logger) {
	actorID, ok := auth.UserIDFromContext(ctx)
	if !ok {
		h.v2Writer.WriteError(ctx, w, fmt.Errorf("%w: missing authenticated actor", materials.ErrInvalidInput), logger)
		return
	}
	key, err := handlerutil.ParseUUID(r.Header.Get("Idempotency-Key"))
	if err != nil {
		h.v2Writer.WriteError(ctx, w, fmt.Errorf("%w: a valid Idempotency-Key header is required", materials.ErrInvalidInput), logger)
		return
	}
	if request.ExpectedRevision == nil {
		h.v2Writer.WriteError(ctx, w, fmt.Errorf("%w: expectedRevision is required for v2 courses", materials.ErrInvalidInput), logger)
		return
	}

	result, err := h.publisher.SetStatus(ctx, materials.SetStatusInput{
		CourseID:         id,
		ActorID:          actorID,
		Method:           r.Method,
		Path:             r.URL.Path,
		IdempotencyKey:   key,
		TargetStatus:     string(request.Status),
		ExpectedRevision: *request.ExpectedRevision,
		RawBody:          raw,
	})
	if err != nil {
		h.v2Writer.WriteError(ctx, w, err, logger)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(result.Status)
	if _, err := w.Write(result.Body); err != nil {
		logger.Warn("failed to write status response body")
	}
}

func parseListInput(r *http.Request) (ListInput, error) {
	query := r.URL.Query()
	page, err := parseIntQuery(query.Get("page"), query.Has("page"), defaultPage)
	if err != nil || page < 1 {
		return ListInput{}, fmt.Errorf("%w: page must be a positive integer", errInvalidCoursePayload)
	}
	pageSize, err := parseIntQuery(query.Get("pageSize"), query.Has("pageSize"), defaultPageSize)
	if err != nil || pageSize < 1 || pageSize > maxPageSize {
		return ListInput{}, fmt.Errorf("%w: pageSize must be between 1 and %d", errInvalidCoursePayload, maxPageSize)
	}

	var status *CourseStatus
	if query.Has("status") {
		value := CourseStatus(query.Get("status"))
		if !validCourseStatus(value) {
			return ListInput{}, fmt.Errorf("%w: unknown course status", errInvalidCoursePayload)
		}
		status = &value
	}

	var search *string
	if query.Has("search") {
		raw := query.Get("search")
		if length := len([]rune(raw)); length < 1 || length > maxCourseSearchLength {
			return ListInput{}, fmt.Errorf("%w: search must be between 1 and %d characters", errInvalidCoursePayload, maxCourseSearchLength)
		}
		search = &raw
	}

	return ListInput{Page: page, PageSize: pageSize, Status: status, Search: search}, nil
}

func parseIntQuery(raw string, present bool, fallback int32) (int32, error) {
	if !present {
		return fallback, nil
	}
	value, err := strconv.ParseInt(raw, 10, 32)
	if err != nil {
		return 0, err
	}
	return int32(value), nil
}
