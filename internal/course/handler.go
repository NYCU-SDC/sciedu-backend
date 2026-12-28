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
	"sciedu-backend/internal/resourcecreate"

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

// StatusPublisher handles v2 status writes (implemented by materials.Service);
// a nil publisher serves only the legacy path.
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
	createCourse  func(context.Context, resourcecreate.Scope, CreateParams) (resourcecreate.Response, error)
	catalog       func(context.Context) (map[string]bool, error)
	service       *Service
	publisher     StatusPublisher
	logger        *zap.Logger
	problemWriter *problemutil.HttpWriter
	v2Writer      *problemutil.HttpWriter
	validator     *validator.Validate
}

type courseListItem struct {
	courseResponse
	Editable          bool    `json:"editable"`
	EditBlockedReason *string `json:"editBlockedReason"`
}
type courseResponse struct {
	Revision     int64                  `json:"revision"`
	Presentation json.RawMessage        `json:"presentation,omitempty"`
	Preset       *materials.PresetState `json:"preset,omitempty"`
	ID           uuid.UUID              `json:"id"`
	Code         string                 `json:"code"`
	Title        string                 `json:"title"`
	Description  *string                `json:"description,omitempty"`
	Status       CourseStatus           `json:"status"`
	CreatedAt    time.Time              `json:"createdAt"`
	UpdatedAt    time.Time              `json:"updatedAt"`
}

type paginatedCoursesResponse struct {
	Items       []courseListItem `json:"items"`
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
			if problem := resourcecreate.Problem(err); problem.Status != 0 {
				return problem
			}
			if errors.Is(err, materials.ErrCourseNotEditable) || errors.Is(err, materials.ErrRevisionConflict) {
				return materials.ProblemMapping(err)
			}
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

	items := make([]courseListItem, 0, len(page.Items))
	ids := h.presetIDs(ctx, page.Items)
	for _, item := range page.Items {
		editable, reason := materials.ProjectEditability(string(item.UsageState))
		items = append(items, courseListItem{responseFor(item, ids), editable, reason})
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

	scope, err := resourcecreate.ScopeFromRequest(r)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	if h.createCourse == nil {
		h.problemWriter.WriteError(ctx, w, errors.New("course creation unavailable"), logger)
		return
	}
	result, err := h.createCourse(ctx, scope, CreateParams(request))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	resourcecreate.WriteResponse(w, result)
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
	handlerutil.WriteJSONResponse(w, http.StatusOK, responseFor(record, h.presetIDs(ctx, []Record{record})))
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
	handlerutil.WriteJSONResponse(w, http.StatusOK, responseFor(record, h.presetIDs(ctx, []Record{record})))
}

func (h *Handler) UpdateStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	id, err := handlerutil.ParseUUID(r.PathValue("id"))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	// Read the body once (v2 needs the raw bytes), then feed a copy to the shared parse.
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxStatusBodyBytes+1))
	if err != nil || len(raw) > maxStatusBodyBytes || !json.Valid(raw) {
		h.problemWriter.WriteError(ctx, w, fmt.Errorf("%w: cannot read request body", errInvalidCoursePayload), logger)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	var request updateCourseStatusRequest
	if err := handlerutil.ParseAndValidateRequestBody(ctx, h.validator, r, &request); err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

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

	record, err := h.service.UpdateStatus(ctx, id, request.Status, request.ExpectedRevision)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	handlerutil.WriteJSONResponse(w, http.StatusOK, responseFor(record, h.presetIDs(ctx, []Record{record})))
}

// updateStatusV2 requires actor + Idempotency-Key + expectedRevision, then
// delegates the validated, revision-locked write to the materials publisher.
func (h *Handler) updateStatusV2(ctx context.Context, w http.ResponseWriter, r *http.Request, id uuid.UUID, request updateCourseStatusRequest, raw []byte, logger *zap.Logger) {
	actorID, ok := auth.UserIDFromContext(ctx)
	if !ok {
		h.v2Writer.WriteError(ctx, w, fmt.Errorf("%w: missing authenticated actor", materials.ErrInvalidInput), logger)
		return
	}
	key, err := handlerutil.ParseUUID(r.Header.Get("Idempotency-Key"))
	if err != nil || len(r.Header.Values("Idempotency-Key")) != 1 {
		h.v2Writer.WriteError(ctx, w, fmt.Errorf("%w: a valid Idempotency-Key header is required", materials.ErrInvalidInput), logger)
		return
	}
	if request.ExpectedRevision == nil || *request.ExpectedRevision < 1 {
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

func (h *Handler) WithCreation(runner *resourcecreate.Runner) *Handler {
	h.createCourse = func(ctx context.Context, scope resourcecreate.Scope, params CreateParams) (resourcecreate.Response, error) {
		return h.service.createIdempotent(ctx, runner, scope, params)
	}
	return h
}
func (h *Handler) WithPresetCatalog(fetch func(context.Context) (map[string]bool, error)) *Handler {
	h.catalog = fetch
	return h
}
func (h *Handler) presetIDs(ctx context.Context, records []Record) map[string]bool {
	for _, r := range records {
		if r.PresetID != nil && h.catalog != nil {
			ids, err := h.catalog(ctx)
			if err == nil {
				return ids
			}
			break
		}
	}
	return nil
}
func responseFor(r Record, ids map[string]bool) courseResponse {
	result := courseResponse{ID: r.ID, Code: r.Code, Title: r.Title, Description: r.Description, Status: r.Status, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, Revision: r.Revision, Presentation: r.Presentation}
	if r.PresetSelection != "" {
		result.Preset = &materials.PresetState{Selection: r.PresetSelection, PresetID: r.PresetID}
		if r.PresetID != nil {
			availability := "UNKNOWN"
			if ids != nil {
				availability = "REMOVED"
				if ids[*r.PresetID] {
					availability = "AVAILABLE"
				}
			}
			result.Preset.Availability = &availability
		}
	}
	return result
}
