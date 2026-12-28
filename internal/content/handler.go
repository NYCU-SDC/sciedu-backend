package content

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"sciedu-backend/internal/auth"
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

const defaultUploadDir = "contents"
const defaultMaxMediaUploadBytes = 200 << 20

// TEXT has no contract-level maximum. This is a transport memory budget.
const maxTextJSONBytes = 5 << 20

// Allows even escaped UUID bytes and generous JSON framing for 100 IDs.
const maxTextBatchJSONBytes = 128 << 10
const maxMultipartFormOverheadBytes = 1 << 20

var maxMediaUploadBytes int64 = defaultMaxMediaUploadBytes

type Handler struct {
	createMedia   func(context.Context, resourcecreate.Scope, mediaInput) (resourcecreate.Response, error)
	reads         resourceReader
	createText    func(context.Context, resourcecreate.Scope, string) (resourcecreate.Response, error)
	service       HandlerService
	logger        *zap.Logger
	problemWriter *problemutil.HttpWriter
	validator     *validator.Validate
}

type resourceReader interface {
	MediaDownload(ctx context.Context, id uuid.UUID) (mediaDownload, error)
	ListTextContents(ctx context.Context, page, pageSize int32) (TextPage, error)
	BatchGetTextContents(ctx context.Context, ids []uuid.UUID) ([]Content, error)
	GetTextContent(ctx context.Context, id uuid.UUID) (Content, error)
}

type HandlerService interface {
	DeleteContent(ctx context.Context, id uuid.UUID) error
}

type createTextRequest struct {
	Content string `json:"content" validate:"required,min=1"`
}

type batchTextRequest struct {
	IDs []uuid.UUID `json:"ids" validate:"required,min=1,max=100,dive,required"`
}

type contentResponse struct {
	ID      uuid.UUID `json:"id"`
	Type    string    `json:"type"`
	Content string    `json:"content"`
}

type paginatedTextResponse struct {
	Items       []contentResponse `json:"items"`
	TotalPages  int32             `json:"totalPages"`
	TotalItems  int32             `json:"totalItems"`
	CurrentPage int32             `json:"currentPage"`
	PageSize    int32             `json:"pageSize"`
	HasNextPage bool              `json:"hasNextPage"`
}

func NewHandler(service HandlerService, logger *zap.Logger) *Handler {
	if logger == nil {
		logger = zap.NewNop()
	}

	return &Handler{
		service: service,
		logger:  logger,
		problemWriter: problemutil.NewWithMapping(func(err error) problemutil.Problem {
			if problem := resourcecreate.Problem(err); problem.Status != 0 {
				return problem
			}
			if errors.Is(err, errMediaContentTooLarge) || errors.Is(err, errMaterialImagePixelLimit) {
				return problemutil.Problem{
					Title:  "Payload Too Large",
					Status: http.StatusRequestEntityTooLarge,
					Type:   "urn:sciedu:problem:MEDIA_TOO_LARGE",
					Detail: err.Error(),
				}
			}
			if errors.Is(err, errUnsupportedMaterialImage) {
				return problemutil.Problem{Title: "Unsupported Media Type", Status: http.StatusUnsupportedMediaType,
					Type: "urn:sciedu:problem:UNSUPPORTED_MEDIA", Detail: err.Error()}
			}
			if errors.Is(err, errInvalidContentPayload) || errors.Is(err, errInvalidMaterialImage) || errors.Is(err, errEmptyMediaContent) {
				return problemutil.NewValidateProblem(err.Error())
			}
			if errors.Is(err, errContentPending) {
				return problemutil.Problem{Title: "Conflict", Status: http.StatusConflict, Type: "urn:sciedu:problem:REQUEST_IN_PROGRESS", Detail: err.Error()}
			}
			// Immutable references must be replaced in the document before deletion.
			if errors.Is(err, errContentReferenced) || errors.Is(err, databaseutil.ErrForeignKeyViolation) {
				return problemutil.Problem{
					Title:  "Conflict",
					Status: http.StatusConflict,
					Type:   "urn:sciedu:problem:EDITOR_DOCUMENT_REQUIRED",
					Detail: errContentReferenced.Error(),
				}
			}
			if errors.Is(err, errContentDeletionUnverified) {
				return problemutil.Problem{Title: "Conflict", Status: http.StatusConflict,
					Type: "urn:sciedu:problem:COURSE_NOT_EDITABLE", Detail: err.Error()}
			}
			return problemutil.Problem{}
		}),
		validator: validator.New(),
	}
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux, middlewares *middlewareutil.Set, authorizer *auth.Authorizer) {
	handle := func(pattern string, fn http.HandlerFunc) {
		if middlewares != nil {
			fn = middlewares.HandlerFunc(fn)
		}
		mux.HandleFunc(pattern, fn)
	}

	manage := authorizer.RequireAnyRole(auth.ADMIN, auth.EXPERIMENTER)
	handle("POST /api/content/media", manage(h.CreateMedia))
	if h.reads != nil {
		handle("GET /api/content/media/{id}", h.StreamMedia)
		handle("GET /api/content/text", h.ListText)
		handle("POST /api/content/text/batch", h.BatchGetText)
		handle("GET /api/content/text/{id}", h.GetText)
	}
	handle("POST /api/content/text", manage(h.CreateText))
	handle("DELETE /api/content/{id}", manage(h.Delete))
}

func (h *Handler) WithTextCreation(service *Service, runner *resourcecreate.Runner) *Handler {
	h.createText = func(ctx context.Context, scope resourcecreate.Scope, text string) (resourcecreate.Response, error) {
		return service.createOwnedText(ctx, runner, scope, text)
	}
	return h
}

func (h *Handler) WithMediaCreation(service *Service, runner *resourcecreate.Runner) *Handler {
	h.createMedia = func(ctx context.Context, scope resourcecreate.Scope, load mediaInput) (resourcecreate.Response, error) {
		return service.runMediaCreation(ctx, runner, scope, defaultUploadDir, load)
	}
	return h
}

func (h *Handler) CreateMedia(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)
	scope, err := resourcecreate.ScopeFromRequest(r)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	if h.createMedia == nil {
		h.problemWriter.WriteError(ctx, w, errors.New("media creation is not configured"), logger)
		return
	}
	// A context deadline alone cannot interrupt a blocked request-body read.
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Now().Add(mediaUploadReadTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	bodyRead := false
	defer func() {
		if bodyRead {
			_ = controller.SetReadDeadline(time.Time{})
		}
	}()
	r.Body = http.MaxBytesReader(w, r.Body, maxMediaUploadBytes+maxMultipartFormOverheadBytes)
	response, err := h.createMedia(ctx, scope, func(dir string, ensureDirectory func() error) (MediaUploadRequest, string, error) {
		upload, purpose, err := readMediaMultipart(r, dir, ensureDirectory)
		bodyRead = err == nil
		return upload, purpose, err
	})
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	resourcecreate.WriteResponse(w, response)
}

func (h *Handler) StreamMedia(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	id, err := h.parseID(r.PathValue("id"))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	item, err := h.reads.MediaDownload(ctx, id)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	path := item.path
	f, err := os.Open(path)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	defer func() {
		if cerr := f.Close(); cerr != nil {
			logger.Warn("failed to close media file", zap.String("path", path), zap.Error(cerr))
		}
	}()

	info, err := f.Stat()
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/octet-stream")
	disposition := "attachment"
	if item.mimeType != "" {
		disposition = "inline"
		w.Header().Set("Content-Type", item.mimeType)
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": filepath.Base(path)}))
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, f); err != nil {
		logger.Warn("failed to stream media", zap.Error(err))
	}
}

func (h *Handler) ListText(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	page, pageSize, err := parsePaginationParams(r)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	result, err := h.reads.ListTextContents(ctx, page, pageSize)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	resp := paginatedTextResponse{
		Items:       make([]contentResponse, 0, len(result.Items)),
		TotalPages:  result.TotalPages,
		TotalItems:  result.TotalItems,
		CurrentPage: result.CurrentPage,
		PageSize:    result.PageSize,
		HasNextPage: result.HasNextPage,
	}

	for _, it := range result.Items {
		resp.Items = append(resp.Items, toContentResponse(it))
	}

	handlerutil.WriteJSONResponse(w, http.StatusOK, resp)
}

func (h *Handler) CreateText(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	scope, err := resourcecreate.ScopeFromRequest(r)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	var req createTextRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxTextJSONBytes)
	if err := handlerutil.ParseAndValidateRequestBody(ctx, h.validator, r, &req); err != nil {
		h.problemWriter.WriteError(ctx, w, fmt.Errorf("%w: %v", errInvalidContentPayload, err), logger)
		return
	}

	if h.createText == nil {
		h.problemWriter.WriteError(ctx, w, errors.New("text creation is not configured"), logger)
		return
	}
	response, err := h.createText(ctx, scope, req.Content)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	resourcecreate.WriteResponse(w, response)
}

func (h *Handler) BatchGetText(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	var req batchTextRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxTextBatchJSONBytes)
	if err := handlerutil.ParseAndValidateRequestBody(ctx, h.validator, r, &req); err != nil {
		h.problemWriter.WriteError(ctx, w, fmt.Errorf("%w: %v", errInvalidContentPayload, err), logger)
		return
	}

	items, err := h.reads.BatchGetTextContents(ctx, req.IDs)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	resp := make([]contentResponse, 0, len(items))
	for _, it := range items {
		resp = append(resp, toContentResponse(it))
	}

	handlerutil.WriteJSONResponse(w, http.StatusOK, resp)
}

func (h *Handler) GetText(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	id, err := h.parseID(r.PathValue("id"))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	item, err := h.reads.GetTextContent(ctx, id)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	handlerutil.WriteJSONResponse(w, http.StatusOK, toContentResponse(item))
}

func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	id, err := h.parseID(r.PathValue("id"))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	if err := h.service.DeleteContent(ctx, id); err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func parsePaginationParams(r *http.Request) (int32, int32, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: invalid query encoding", errInvalidContentPayload)
	}
	page, err := parsePaginationInt(query, "page", defaultPage)
	if err != nil {
		return 0, 0, err
	}
	pageSize, err := parsePaginationInt(query, "pageSize", defaultPageSize)
	if err != nil {
		return 0, 0, err
	}
	_, err = textPageOffset(page, pageSize)
	return page, pageSize, err
}

func parsePaginationInt(query url.Values, name string, fallback int32) (int32, error) {
	if !query.Has(name) {
		return fallback, nil
	}
	value, err := strconv.ParseInt(query.Get(name), 10, 32)
	if err != nil {
		return 0, fmt.Errorf("%w: invalid %s query", errInvalidContentPayload, name)
	}
	return int32(value), nil
}

func toContentResponse(c Content) contentResponse {
	return contentResponse{
		ID:      c.ID,
		Type:    enumToString(c.Type),
		Content: c.Content,
	}
}

func enumToString(v interface{}) string {
	switch t := v.(type) {
	case string:
		return t
	case []byte:
		return string(t)
	default:
		return fmt.Sprint(v)
	}
}

func (h *Handler) parseID(raw string) (uuid.UUID, error) {
	return handlerutil.ParseUUID(raw)
}
