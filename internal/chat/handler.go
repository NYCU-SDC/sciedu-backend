package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	handlerutil "github.com/NYCU-SDC/summer/pkg/handler"
	logutil "github.com/NYCU-SDC/summer/pkg/log"
	middlewareutil "github.com/NYCU-SDC/summer/pkg/middleware"
	problemutil "github.com/NYCU-SDC/summer/pkg/problem"
	"github.com/go-playground/validator/v10"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"sciedu-backend/internal/auth"
)

type Store interface {
	Presets(context.Context) ([]Preset, error)
	CourseChat(context.Context, uuid.UUID, CourseContext, bool) (*uuid.UUID, bool, error)
	CreateChat(ctx context.Context, userID uuid.UUID) (uuid.UUID, error)
	GetChat(ctx context.Context, userID uuid.UUID, chatID uuid.UUID) (Chat, []MessageReturn, error)
	CreateMessage(ctx context.Context, userID uuid.UUID, chatID uuid.UUID, content string, previousID uuid.UUID, preset string) (CreateMessageReturn, error)
	Stream(ctx context.Context, userID uuid.UUID, messageID uuid.UUID) (bool, <-chan StreamChunk, <-chan error, func())
	ValidatePreviousID(ctx context.Context, userID uuid.UUID, previousID uuid.UUID, chatID uuid.UUID) error
	ListChats(ctx context.Context, userID uuid.UUID, page, pageSize int32) (ChatPage, error)
	DeleteChat(ctx context.Context, chatID uuid.UUID, userID uuid.UUID) error
}

type Handler struct {
	logger        *zap.Logger
	problemWriter *problemutil.HttpWriter
	store         Store
	validator     *validator.Validate
}

type CreateMessageRequest struct {
	Content    string    `json:"content" validate:"required"`
	PreviousID uuid.UUID `json:"previousID,omitempty"`
	Preset     string    `json:"preset,omitempty"`
}

type bodyParseError struct{ err error }

func (e bodyParseError) Error() string { return e.err.Error() }
func (e bodyParseError) Unwrap() error { return e.err }

func NewHandler(store Store, logger *zap.Logger) *Handler {
	return &Handler{
		logger: logger,
		problemWriter: problemutil.NewWithMapping(func(err error) problemutil.Problem {
			if errors.Is(err, handlerutil.ErrNotFound) {
				return problemutil.NewNotFoundProblem("chat resource not found")
			}
			var kind courseError
			if errors.As(err, &kind) {
				return kind.problem()
			}
			var bpe bodyParseError
			if errors.As(err, &bpe) {
				return problemutil.NewBadRequestProblem(bpe.Error())
			}
			return problemutil.Problem{}
		}),
		store:     store,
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

	handle("GET /api/chat/presets", authorizer.RequireAnyRole(auth.ADMIN, auth.EXPERIMENTER)(h.ListPresets))
	handle("GET /api/chat/course", h.LookupCourseChat)
	handle("GET /api/chat", h.ListChats)
	handle("POST /api/chat", h.CreateChat)
	handle("GET /api/chat/stream/{messageID}", h.Stream)
	handle("GET /api/chat/{chatID}", h.GetChat)
	handle("DELETE /api/chat/{chatID}", h.DeleteChat)
	handle("POST /api/chat/{chatID}", h.CreateMessage)
}

func (h *Handler) CreateChat(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	userID, ok := auth.UserIDFromContext(ctx)
	if !ok {
		h.problemWriter.WriteError(ctx, w, handlerutil.ErrUnauthorized, logger)
		return
	}

	var body *struct {
		Course json.RawMessage `json:"courseContext"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	err := dec.Decode(&body)
	if err != io.EOF && (err != nil || body == nil || dec.Decode(new(any)) != io.EOF) {
		h.problemWriter.WriteError(ctx, w, bodyParseError{errors.New("invalid chat request")}, logger)
		return
	}
	if body != nil && body.Course != nil {
		var scope CourseContext
		contextDecoder := json.NewDecoder(bytes.NewReader(body.Course))
		contextDecoder.DisallowUnknownFields()
		if err := contextDecoder.Decode(&scope); err != nil {
			h.problemWriter.WriteError(ctx, w, bodyParseError{err}, logger)
			return
		}
		h.courseChat(w, r, scope, true)
		return
	}
	chatID, err := h.store.CreateChat(ctx, userID)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	handlerutil.WriteJSONResponse(w, http.StatusCreated, map[string]uuid.UUID{"chatId": chatID})
}

func (h *Handler) GetChat(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	chatID, err := handlerutil.ParseUUID(r.PathValue("chatID"))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	userID, ok := auth.UserIDFromContext(ctx)
	if !ok {
		h.problemWriter.WriteError(ctx, w, handlerutil.ErrUnauthorized, logger)
		return
	}

	status := http.StatusOK

	chat, messages, err := h.store.GetChat(ctx, userID, chatID)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	// 200

	if messages == nil {
		messages = []MessageReturn{}
	}

	handlerutil.WriteJSONResponse(w, status, map[string]interface{}{
		"id":        chat.ID,
		"title":     chat.Title,
		"createdAt": chat.CreatedAt,
		"updatedAt": chat.UpdatedAt,
		"messages":  messages,
	})
}

func (h *Handler) CreateMessage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	chatID, err := handlerutil.ParseUUID(r.PathValue("chatID"))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	var req CreateMessageRequest
	if err := handlerutil.ParseAndValidateRequestBody(ctx, h.validator, r, &req); err != nil {
		h.problemWriter.WriteError(ctx, w, bodyParseError{err}, logger)
		return
	}

	userID, ok := auth.UserIDFromContext(ctx)
	if !ok {
		h.problemWriter.WriteError(ctx, w, handlerutil.ErrUnauthorized, logger)
		return
	}

	err = h.store.ValidatePreviousID(ctx, userID, req.PreviousID, chatID)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	message, err := h.store.CreateMessage(ctx, userID, chatID, req.Content, req.PreviousID, req.Preset)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	handlerutil.WriteJSONResponse(w, http.StatusCreated, message)
}

func (h *Handler) Stream(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	messageID, err := handlerutil.ParseUUID(r.PathValue("messageID"))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	userID, ok := auth.UserIDFromContext(ctx)
	if !ok {
		h.problemWriter.WriteError(ctx, w, handlerutil.ErrUnauthorized, logger)
		return
	}

	ok, chunks, errs, cleanup := h.store.Stream(ctx, userID, messageID)
	if !ok {
		h.problemWriter.WriteError(ctx, w, handlerutil.NewNotFoundError("stream", "messageID", messageID.String(), ""), logger)
		return
	}
	defer cleanup()

	flusher, ok := w.(http.Flusher)
	if !ok {
		h.problemWriter.WriteError(ctx, w, fmt.Errorf("streaming unsupported"), logger)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	for {
		if chunks == nil && errs == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case err, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			if err := writeSSEError(w, flusher, err); err != nil {
				logger.Warn("failed to write SSE error", zap.Error(err))
			}
			return
		case chunk, ok := <-chunks:
			if !ok {
				chunks = nil
				continue
			}

			if err := writeSSEData(w, flusher, chunk); err != nil {
				logger.Warn("failed to write SSE chunk", zap.Error(err))
				return
			}
			if chunk.Terminal() {
				return
			}
		}
	}

}

func (h *Handler) ListChats(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	userID, ok := auth.UserIDFromContext(ctx)
	if !ok {
		h.problemWriter.WriteError(ctx, w, handlerutil.ErrUnauthorized, logger)
		return
	}

	page, pageSize, err := parsePaginationParams(r)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	result, err := h.store.ListChats(ctx, userID, page, pageSize)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	handlerutil.WriteJSONResponse(w, http.StatusOK, result)
}

func (h *Handler) DeleteChat(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logutil.WithContext(ctx, h.logger)

	chatID, err := handlerutil.ParseUUID(r.PathValue("chatID"))
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	userID, ok := auth.UserIDFromContext(ctx)
	if !ok {
		h.problemWriter.WriteError(ctx, w, handlerutil.ErrUnauthorized, logger)
		return
	}

	err = h.store.DeleteChat(ctx, chatID, userID)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func parsePaginationParams(r *http.Request) (int32, int32, error) {
	var page, pageSize int32

	pageRaw := r.URL.Query().Get("page")
	if pageRaw != "" {
		parsed, err := strconv.ParseInt(pageRaw, 10, 32)
		if err != nil || parsed < 1 {
			return 0, 0, bodyParseError{fmt.Errorf("invalid page: %s", pageRaw)}
		}
		page = int32(parsed)
	}

	pageSizeRaw := r.URL.Query().Get("pageSize")
	if pageSizeRaw != "" {
		parsed, err := strconv.ParseInt(pageSizeRaw, 10, 32)
		if err != nil || parsed < 1 {
			return 0, 0, bodyParseError{fmt.Errorf("invalid pageSize: %s", pageSizeRaw)}
		}
		pageSize = int32(parsed)
	}

	return page, pageSize, nil
}

func writeSSEData(w http.ResponseWriter, flusher http.Flusher, chunk StreamChunk) error {
	b, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	// SSE format: data: <json>\n\n
	if _, err := w.Write([]byte("data: ")); err != nil {
		return err
	}
	if _, err := w.Write(b); err != nil {
		return err
	}
	if _, err := w.Write([]byte("\n\n")); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

func writeSSEError(w http.ResponseWriter, flusher http.Flusher, streamErr error) error {
	b, err := json.Marshal(AgentEvent{
		Type:  AgentEventError,
		Error: streamErr.Error(),
		Code:  streamCode(streamErr),
	})
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte("data: ")); err != nil {
		return err
	}
	if _, err := w.Write(b); err != nil {
		return err
	}
	if _, err := w.Write([]byte("\n\n")); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

func (e courseError) problem() problemutil.Problem {
	status := http.StatusConflict
	if e == serviceUnavailable || e == catalogUnavailable {
		status = http.StatusServiceUnavailable
	}
	return problemutil.Problem{Status: status, Title: http.StatusText(status), Type: "urn:sciedu:problem:" + string(e), Detail: e.Error()}
}
func (h *Handler) ListPresets(w http.ResponseWriter, r *http.Request) {
	items, err := h.store.Presets(r.Context())
	if err != nil {
		h.problemWriter.WriteError(r.Context(), w, err, h.logger)
		return
	}
	handlerutil.WriteJSONResponse(w, http.StatusOK, map[string][]Preset{"items": items})
}
func (h *Handler) LookupCourseChat(w http.ResponseWriter, r *http.Request) {
	var c CourseContext
	for _, p := range []struct {
		name string
		id   *uuid.UUID
	}{{"experimentId", &c.ExperimentID}, {"courseId", &c.CourseID}, {"pageId", &c.PageID}} {
		id, err := handlerutil.ParseUUID(r.URL.Query().Get(p.name))
		if err != nil {
			h.problemWriter.WriteError(r.Context(), w, err, h.logger)
			return
		}
		*p.id = id
	}
	h.courseChat(w, r, c, false)
}
func (h *Handler) courseChat(w http.ResponseWriter, r *http.Request, c CourseContext, create bool) {
	ctx := r.Context()
	user, ok := auth.UserIDFromContext(ctx)
	if !ok {
		h.problemWriter.WriteError(ctx, w, handlerutil.ErrUnauthorized, h.logger)
		return
	}
	if !c.valid() {
		h.problemWriter.WriteError(ctx, w, bodyParseError{errors.New("incomplete course context")}, h.logger)
		return
	}
	id, created, err := h.store.CourseChat(ctx, user, c, create)
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, h.logger)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	handlerutil.WriteJSONResponse(w, status, map[string]*uuid.UUID{"chatId": id})
}
