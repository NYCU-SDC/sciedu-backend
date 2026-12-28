package content

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sciedu-backend/internal/auth"
	"sciedu-backend/internal/resourcecreate"

	middlewareutil "github.com/NYCU-SDC/summer/pkg/middleware"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

type fakeHandlerService struct {
	createMediaContentFn func(ctx context.Context, upload MediaUploadRequest) (Content, error)
	getMediaContentFn    func(ctx context.Context, id uuid.UUID) (Content, error)
	listTextContentsFn   func(ctx context.Context, page, pageSize int32) (TextPage, error)
	createTextContentFn  func(ctx context.Context, content string) (Content, error)
	batchGetTextFn       func(ctx context.Context, ids []uuid.UUID) ([]Content, error)
	getTextContentFn     func(ctx context.Context, id uuid.UUID) (Content, error)
	getContentFn         func(ctx context.Context, id uuid.UUID) (Content, error)
	deleteContentFn      func(ctx context.Context, id uuid.UUID) error
}

func (f *fakeHandlerService) CreateMediaContent(ctx context.Context, upload MediaUploadRequest) (Content, error) {
	if f.createMediaContentFn != nil {
		return f.createMediaContentFn(ctx, upload)
	}
	return Content{}, nil
}

func (f *fakeHandlerService) GetMediaContent(ctx context.Context, id uuid.UUID) (Content, error) {
	if f.getMediaContentFn != nil {
		return f.getMediaContentFn(ctx, id)
	}
	return Content{}, nil
}

func (f *fakeHandlerService) MediaDownload(ctx context.Context, id uuid.UUID) (mediaDownload, error) {
	item, err := f.GetMediaContent(ctx, id)
	return mediaDownload{path: item.Content}, err
}

func (f *fakeHandlerService) ListTextContents(ctx context.Context, page, pageSize int32) (TextPage, error) {
	if f.listTextContentsFn != nil {
		return f.listTextContentsFn(ctx, page, pageSize)
	}
	return TextPage{}, nil
}

func (f *fakeHandlerService) CreateTextContent(ctx context.Context, content string) (Content, error) {
	if f.createTextContentFn != nil {
		return f.createTextContentFn(ctx, content)
	}
	return Content{}, nil
}

func (f *fakeHandlerService) BatchGetTextContents(ctx context.Context, ids []uuid.UUID) ([]Content, error) {
	if f.batchGetTextFn != nil {
		return f.batchGetTextFn(ctx, ids)
	}
	return nil, nil
}

func (f *fakeHandlerService) GetTextContent(ctx context.Context, id uuid.UUID) (Content, error) {
	if f.getTextContentFn != nil {
		return f.getTextContentFn(ctx, id)
	}
	return Content{}, nil
}

func (f *fakeHandlerService) GetContent(ctx context.Context, id uuid.UUID) (Content, error) {
	if f.getContentFn != nil {
		return f.getContentFn(ctx, id)
	}
	return Content{}, nil
}

func (f *fakeHandlerService) DeleteContent(ctx context.Context, id uuid.UUID) error {
	if f.deleteContentFn != nil {
		return f.deleteContentFn(ctx, id)
	}
	return nil
}

func newContentTestMux(svc *fakeHandlerService) *http.ServeMux {
	return newContentRoleMux(svc, uuid.New(), []auth.Role{auth.ADMIN})
}

type contentRoleQuerier []auth.Role

func (roles contentRoleQuerier) ActiveUserRoles(context.Context, uuid.UUID) ([]auth.Role, error) {
	return roles, nil
}

func newContentRoleMux(svc *fakeHandlerService, actor uuid.UUID, roles []auth.Role) *http.ServeMux {
	h := NewHandler(svc, zap.NewNop())
	h.reads = svc
	h.createMedia = func(ctx context.Context, _ resourcecreate.Scope, load mediaInput) (_ resourcecreate.Response, retErr error) {
		dir, err := os.MkdirTemp("", "media-handler-test-")
		if err != nil {
			return resourcecreate.Response{}, err
		}
		defer func() {
			if err := os.RemoveAll(dir); err != nil {
				retErr = errors.Join(retErr, err)
			}
		}()
		upload, _, err := load(dir, func() error { return nil })
		if err != nil {
			return resourcecreate.Response{}, err
		}
		if upload.spool != nil {
			defer func() {
				if err := upload.spool.Close(); err != nil {
					retErr = errors.Join(retErr, err)
				}
			}()
		}
		item, err := svc.CreateMediaContent(ctx, upload)
		if err != nil {
			return resourcecreate.Response{}, err
		}
		return resourcecreate.Created(toContentResponse(item))
	}
	h.createText = func(ctx context.Context, _ resourcecreate.Scope, text string) (resourcecreate.Response, error) {
		item, err := svc.CreateTextContent(ctx, text)
		if err != nil {
			return resourcecreate.Response{}, err
		}
		return resourcecreate.Created(toContentResponse(item))
	}
	mux := http.NewServeMux()
	set := middlewareutil.NewSet(func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if actor != uuid.Nil {
				r = r.WithContext(auth.ContextWithUserID(r.Context(), actor))
			}
			next(w, r)
		}
	})
	h.RegisterRoutes(mux, set, auth.NewAuthorizer(contentRoleQuerier(roles), nil))
	return mux
}

func TestCreateText(t *testing.T) {
	id := uuid.New()
	tests := []struct {
		name       string
		body       string
		service    *fakeHandlerService
		wantStatus int
		assertBody func(t *testing.T, body string)
	}{
		{
			name:       "invalid payload",
			body:       `{}`,
			service:    &fakeHandlerService{},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "malformed JSON",
			body:       `{"content":`,
			service:    &fakeHandlerService{},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "success",
			body: `{"content":"hello"}`,
			service: &fakeHandlerService{
				createTextContentFn: func(context.Context, string) (Content, error) {
					return Content{ID: id, Type: "TEXT", Content: "hello"}, nil
				},
			},
			wantStatus: http.StatusCreated,
			assertBody: func(t *testing.T, body string) {
				t.Helper()
				var got map[string]any
				if err := json.Unmarshal([]byte(body), &got); err != nil {
					t.Fatalf("decode body: %v", err)
				}
				if got["type"] != "TEXT" || got["content"] != "hello" {
					t.Fatalf("unexpected response body: %v", got)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/content/text", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", uuid.NewString())

			newContentTestMux(tt.service).ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Fatalf("status mismatch: want %d got %d body=%s", tt.wantStatus, rec.Code, rec.Body.String())
			}
			if tt.assertBody != nil {
				tt.assertBody(t, rec.Body.String())
			}
		})
	}
}

func TestTextCreationRequiresAuthorizationAndKey(t *testing.T) {
	for _, tt := range []struct {
		name string
		role auth.Role
		key  string
		want int
	}{
		{"student before key validation", auth.STUDENT, "", http.StatusForbidden},
		{"student with valid key", auth.STUDENT, uuid.NewString(), http.StatusForbidden},
		{"missing key", auth.ADMIN, "", http.StatusBadRequest},
		{"malformed key", auth.EXPERIMENTER, "bad", http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mux := newContentRoleMux(&fakeHandlerService{
				createTextContentFn: func(context.Context, string) (Content, error) {
					t.Fatal("unauthorized or invalid request reached creation")
					return Content{}, nil
				},
			}, uuid.New(), []auth.Role{tt.role})
			req := httptest.NewRequest(http.MethodPost, "/api/content/text", strings.NewReader(`{"content":"hello"}`))
			if tt.key != "" {
				req.Header.Set("Idempotency-Key", tt.key)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tt.want || rec.Header().Get("Content-Type") != "application/problem+json" {
				t.Fatalf("got %d %s, want %d problem response", rec.Code, rec.Body.String(), tt.want)
			}
		})
	}
}

func TestListText(t *testing.T) {
	id := uuid.New()
	tests := []struct {
		name       string
		path       string
		service    *fakeHandlerService
		wantStatus int
		assertBody func(t *testing.T, body string)
	}{
		{
			name:       "invalid query",
			path:       "/api/content/text?page=abc",
			service:    &fakeHandlerService{},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "overflow query",
			path:       "/api/content/text?page=999999999999",
			service:    &fakeHandlerService{},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "success",
			path: "/api/content/text?page=1&pageSize=20",
			service: &fakeHandlerService{
				listTextContentsFn: func(context.Context, int32, int32) (TextPage, error) {
					return TextPage{
						Items:       []Content{{ID: id, Type: "TEXT", Content: "data"}},
						TotalPages:  1,
						TotalItems:  1,
						CurrentPage: 1,
						PageSize:    20,
						HasNextPage: false,
					}, nil
				},
			},
			wantStatus: http.StatusOK,
			assertBody: func(t *testing.T, body string) {
				t.Helper()
				var got map[string]any
				if err := json.Unmarshal([]byte(body), &got); err != nil {
					t.Fatalf("decode body: %v", err)
				}
				items, ok := got["items"].([]any)
				if !ok || len(items) != 1 {
					t.Fatalf("expected one item, got %v", got["items"])
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, tt.path, nil)

			newContentTestMux(tt.service).ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Fatalf("status mismatch: want %d got %d body=%s", tt.wantStatus, rec.Code, rec.Body.String())
			}
			if tt.assertBody != nil {
				tt.assertBody(t, rec.Body.String())
			}
		})
	}
}

func TestListTextPagination(t *testing.T) {
	for _, tt := range []struct {
		query      string
		page, size int32
	}{
		{"", 1, 20},
		{"?page=2", 2, 20},
		{"?pageSize=1", 1, 1},
		{"?page=2147483647&pageSize=100", 2147483647, 100},
		{"?page=", 0, 0},
		{"?page=0", 0, 0},
		{"?page=-1", 0, 0},
		{"?page=2147483648", 0, 0},
		{"?page=%xx", 0, 0},
		{"?pageSize=", 0, 0},
		{"?pageSize=0", 0, 0},
		{"?pageSize=-1", 0, 0},
		{"?pageSize=101", 0, 0},
		{"?pageSize=2147483648", 0, 0},
		{"?pageSize=1.5", 0, 0},
	} {
		t.Run(tt.query, func(t *testing.T) {
			called := false
			svc := &fakeHandlerService{listTextContentsFn: func(_ context.Context, page, size int32) (TextPage, error) {
				called = true
				if page != tt.page || size != tt.size {
					t.Fatalf("got page=%d size=%d, want page=%d size=%d", page, size, tt.page, tt.size)
				}
				return TextPage{CurrentPage: page, PageSize: size}, nil
			}}
			rec := httptest.NewRecorder()
			newContentTestMux(svc).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/content/text"+tt.query, nil))
			want := http.StatusOK
			if tt.page == 0 {
				want = http.StatusBadRequest
			}
			if rec.Code != want || called != (want == http.StatusOK) {
				t.Fatalf("got status=%d called=%t, want status=%d", rec.Code, called, want)
			}
		})
	}
}

func TestBatchTextInputValidation(t *testing.T) {
	ids := make([]uuid.UUID, 101)
	for i := range ids {
		ids[i] = uuid.New()
	}
	for _, tt := range []struct {
		name string
		ids  any
		want []uuid.UUID
	}{
		{"empty", ids[:0], nil},
		{"invalid UUID", []string{ids[0].String(), "not-a-uuid"}, nil},
		{"one ID", ids[:1], ids[:1]},
		{"one hundred IDs", ids[:100], ids[:100]},
		{"too many IDs", ids, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			called := false
			svc := &fakeHandlerService{batchGetTextFn: func(_ context.Context, ids []uuid.UUID) ([]Content, error) {
				called = true
				if !slices.Equal(tt.want, ids) {
					t.Fatalf("batch received unexpected IDs: %v", ids)
				}
				return nil, nil
			}}
			body, err := json.Marshal(map[string]any{"ids": tt.ids})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/content/text/batch", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			newContentTestMux(svc).ServeHTTP(rec, req)
			status := http.StatusOK
			if tt.want == nil {
				status = http.StatusBadRequest
				if got := rec.Header().Get("Content-Type"); got != "application/problem+json" {
					t.Fatalf("expected ProblemDetail, got %q", got)
				}
			}
			if rec.Code != status || called != (tt.want != nil) {
				t.Fatalf("got status=%d called=%t body=%s; want status=%d", rec.Code, called, rec.Body.String(), status)
			}
		})
	}
}

func TestContentJSONBodyLimits(t *testing.T) {
	for _, tt := range []struct {
		path  string
		limit int64
	}{
		{"/api/content/text", maxTextJSONBytes},
		{"/api/content/text/batch", maxTextBatchJSONBytes},
	} {
		t.Run(tt.path, func(t *testing.T) {
			svc := &fakeHandlerService{
				createTextContentFn: func(context.Context, string) (Content, error) {
					t.Fatal("oversized request reached creation")
					return Content{}, nil
				},
				batchGetTextFn: func(context.Context, []uuid.UUID) ([]Content, error) {
					t.Fatal("oversized request reached batch lookup")
					return nil, nil
				},
			}
			req := httptest.NewRequest(http.MethodPost, tt.path, io.LimitReader(zeroImageReader{}, tt.limit+1024))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", uuid.NewString())
			rec := httptest.NewRecorder()
			newContentRoleMux(svc, uuid.New(), []auth.Role{auth.ADMIN}).ServeHTTP(rec, req)
			if req.ContentLength != -1 || rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "request body too large") {
				t.Fatalf("unexpected streaming response: length=%d code=%d body=%s", req.ContentLength, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestContentManagementRouteRoles(t *testing.T) {
	for _, tt := range []struct {
		name  string
		actor uuid.UUID
		roles []auth.Role
		want  int
	}{
		{"unauthenticated", uuid.Nil, nil, http.StatusUnauthorized},
		{"student", uuid.New(), []auth.Role{auth.STUDENT}, http.StatusForbidden},
		{"admin", uuid.New(), []auth.Role{auth.ADMIN}, http.StatusBadRequest},
		{"experimenter", uuid.New(), []auth.Role{auth.EXPERIMENTER}, http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mux := newContentRoleMux(&fakeHandlerService{}, tt.actor, tt.roles)
			for _, route := range []struct{ method, path string }{
				{http.MethodPost, "/api/content/text"},
				{http.MethodPost, "/api/content/media"},
				{http.MethodDelete, "/api/content/invalid-id"},
			} {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(route.method, route.path, strings.NewReader("{}"))
				req.Header.Set("Content-Type", "application/json")
				mux.ServeHTTP(rec, req)
				if rec.Code != tt.want {
					t.Errorf("%s %s returned %d, want %d", route.method, route.path, rec.Code, tt.want)
				}
			}
		})
	}

	mux := newContentRoleMux(&fakeHandlerService{}, uuid.New(), []auth.Role{auth.STUDENT})
	for _, route := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/content/text", ""},
		{http.MethodGet, "/api/content/text/" + uuid.NewString(), ""},
		{http.MethodPost, "/api/content/text/batch", `{"ids":["` + uuid.NewString() + `"]}`},
	} {
		req := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("student %s %s returned %d", route.method, route.path, rec.Code)
		}
	}
}

func TestDelete(t *testing.T) {
	id := uuid.New()
	mediaFile := filepath.Join(t.TempDir(), "to-delete.bin")
	if err := os.WriteFile(mediaFile, []byte("x"), 0o644); err != nil {
		t.Fatalf("write media file: %v", err)
	}
	mediaFileKeep := filepath.Join(t.TempDir(), "to-keep.bin")
	if err := os.WriteFile(mediaFileKeep, []byte("x"), 0o644); err != nil {
		t.Fatalf("write media file: %v", err)
	}
	tests := []struct {
		name       string
		path       string
		service    *fakeHandlerService
		wantStatus int
		assert     func(t *testing.T)
	}{
		{
			name:       "invalid uuid",
			path:       "/api/content/not-a-uuid",
			service:    &fakeHandlerService{},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "success",
			path: "/api/content/" + id.String(),
			service: &fakeHandlerService{
				getContentFn: func(context.Context, uuid.UUID) (Content, error) {
					return Content{ID: id, Type: "TEXT", Content: "x"}, nil
				},
			},
			wantStatus: http.StatusNoContent,
		},
		{
			name: "delete error",
			path: "/api/content/" + id.String(),
			service: &fakeHandlerService{
				getContentFn: func(context.Context, uuid.UUID) (Content, error) {
					return Content{ID: id, Type: "TEXT", Content: "x"}, nil
				},
				deleteContentFn: func(context.Context, uuid.UUID) error {
					return errors.New("boom")
				},
			},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "delete error keeps media file",
			path: "/api/content/" + id.String(),
			service: &fakeHandlerService{
				getContentFn: func(context.Context, uuid.UUID) (Content, error) {
					return Content{ID: id, Type: "MEDIA", Content: mediaFileKeep}, nil
				},
				deleteContentFn: func(context.Context, uuid.UUID) error {
					return errors.New("boom")
				},
			},
			wantStatus: http.StatusInternalServerError,
			assert: func(t *testing.T) {
				t.Helper()
				if _, err := os.Stat(mediaFileKeep); err != nil {
					t.Fatalf("expected media file kept, stat err=%v", err)
				}
			},
		},
		{
			name: "unverified media deletion retains file",
			path: "/api/content/" + id.String(),
			service: &fakeHandlerService{
				getContentFn: func(context.Context, uuid.UUID) (Content, error) {
					return Content{ID: id, Type: "MEDIA", Content: mediaFile}, nil
				},
				deleteContentFn: func(context.Context, uuid.UUID) error {
					return errContentDeletionUnverified
				},
			},
			wantStatus: http.StatusConflict,
			assert: func(t *testing.T) {
				t.Helper()
				if _, err := os.Stat(mediaFile); err != nil {
					t.Fatalf("expected media file retained, stat err=%v", err)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodDelete, tt.path, nil)
			newContentTestMux(tt.service).ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status mismatch: want %d got %d body=%s", tt.wantStatus, rec.Code, rec.Body.String())
			}
			if tt.assert != nil {
				tt.assert(t)
			}
		})
	}
}

func TestCreateMedia(t *testing.T) {
	tests := []struct {
		name       string
		buildReq   func(t *testing.T) *http.Request
		service    *fakeHandlerService
		wantStatus int
	}{
		{
			name: "missing multipart field",
			buildReq: func(t *testing.T) *http.Request {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, "/api/content/media", bytes.NewReader(nil))
				req.Header.Set("Content-Type", "multipart/form-data; boundary=abc")
				return req
			},
			service:    &fakeHandlerService{},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "success",
			buildReq: func(t *testing.T) *http.Request {
				t.Helper()
				var body bytes.Buffer
				writer := multipart.NewWriter(&body)
				part, err := writer.CreateFormFile("content", "a.txt")
				if err != nil {
					t.Fatalf("create form file: %v", err)
				}
				if _, err := part.Write([]byte("hello")); err != nil {
					t.Fatalf("write part: %v", err)
				}
				if err := writer.Close(); err != nil {
					t.Fatalf("close writer: %v", err)
				}
				req := httptest.NewRequest(http.MethodPost, "/api/content/media", &body)
				req.Header.Set("Content-Type", writer.FormDataContentType())
				return req
			},
			service: &fakeHandlerService{
				createMediaContentFn: func(_ context.Context, upload MediaUploadRequest) (Content, error) {
					raw, err := io.ReadAll(upload.Content)
					if err != nil {
						t.Fatalf("read upload content: %v", err)
					}
					if string(raw) != "hello" {
						t.Fatalf("unexpected media input raw=%q filename=%s", string(raw), upload.Filename)
					}
					ext := filepath.Ext(upload.Filename)
					if ext != ".txt" {
						t.Fatalf("expected extension .txt, got %q", ext)
					}
					if _, err := uuid.Parse(strings.TrimSuffix(upload.Filename, ext)); err != nil {
						t.Fatalf("expected generated uuid filename, got %q", upload.Filename)
					}
					if upload.MaxBytes != maxMediaUploadBytes {
						t.Fatalf("expected max bytes %d, got %d", maxMediaUploadBytes, upload.MaxBytes)
					}
					return Content{ID: uuid.New(), Type: "MEDIA", Content: "./contents/a.txt"}, nil
				},
			},
			wantStatus: http.StatusCreated,
		},
		{
			name: "file exceeds upload limit",
			buildReq: func(t *testing.T) *http.Request {
				t.Helper()
				originalMaxMediaUploadBytes := maxMediaUploadBytes
				maxMediaUploadBytes = 8
				t.Cleanup(func() {
					maxMediaUploadBytes = originalMaxMediaUploadBytes
				})
				var body bytes.Buffer
				writer := multipart.NewWriter(&body)
				part, err := writer.CreateFormFile("content", "large.bin")
				if err != nil {
					t.Fatalf("create form file: %v", err)
				}
				if _, err := part.Write(bytes.Repeat([]byte("x"), int(maxMediaUploadBytes)+1)); err != nil {
					t.Fatalf("write part: %v", err)
				}
				if err := writer.Close(); err != nil {
					t.Fatalf("close writer: %v", err)
				}
				req := httptest.NewRequest(http.MethodPost, "/api/content/media", &body)
				req.Header.Set("Content-Type", writer.FormDataContentType())
				return req
			},
			service: &fakeHandlerService{
				createMediaContentFn: func(_ context.Context, upload MediaUploadRequest) (Content, error) {
					raw, err := io.ReadAll(upload.Content)
					if err != nil {
						t.Fatalf("read upload content: %v", err)
					}
					if int64(len(raw)) <= upload.MaxBytes {
						t.Fatalf("expected oversized upload, got %d bytes with limit %d", len(raw), upload.MaxBytes)
					}
					return Content{}, errMediaContentTooLarge
				},
			},
			wantStatus: http.StatusRequestEntityTooLarge,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := tt.buildReq(t)
			req.Header.Set("Idempotency-Key", uuid.NewString())
			newContentTestMux(tt.service).ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status mismatch: want %d got %d body=%s", tt.wantStatus, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestStreamMedia(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.bin")
	if err := os.WriteFile(path, []byte("abc"), 0o644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	id := uuid.New()

	tests := []struct {
		name       string
		path       string
		service    *fakeHandlerService
		wantStatus int
		assertBody func(t *testing.T, rec *httptest.ResponseRecorder)
	}{
		{
			name:       "invalid uuid",
			path:       "/api/content/media/not-a-uuid",
			service:    &fakeHandlerService{},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "success",
			path: "/api/content/media/" + id.String(),
			service: &fakeHandlerService{
				getMediaContentFn: func(context.Context, uuid.UUID) (Content, error) {
					return Content{ID: id, Type: "MEDIA", Content: path}, nil
				},
			},
			wantStatus: http.StatusOK,
			assertBody: func(t *testing.T, rec *httptest.ResponseRecorder) {
				t.Helper()
				if rec.Header().Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "attachment") || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
					t.Fatalf("unexpected headers %v", rec.Header())
				}
				if rec.Body.String() != "abc" {
					t.Fatalf("unexpected streamed body: %q", rec.Body.String())
				}
				if rec.Header().Get("Content-Length") != "3" {
					t.Fatalf("unexpected content-length: %s", rec.Header().Get("Content-Length"))
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, tt.path, nil)
			newContentTestMux(tt.service).ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status mismatch: want %d got %d body=%s", tt.wantStatus, rec.Code, rec.Body.String())
			}
			if tt.assertBody != nil {
				tt.assertBody(t, rec)
			}
		})
	}
}

func TestContentDeleteConflictContract(t *testing.T) {
	for _, tc := range []struct {
		err  error
		kind string
	}{{errContentPending, "REQUEST_IN_PROGRESS"}, {errContentReferenced, "EDITOR_DOCUMENT_REQUIRED"}, {errContentDeletionUnverified, "COURSE_NOT_EDITABLE"}} {
		t.Run(tc.kind, func(t *testing.T) {
			svc := &fakeHandlerService{deleteContentFn: func(context.Context, uuid.UUID) error { return tc.err }}
			rec := httptest.NewRecorder()
			newContentTestMux(svc).ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/content/"+uuid.NewString(), nil))
			var problem struct{ Type string }
			if rec.Code != 409 || rec.Header().Get("Content-Type") != "application/problem+json" || json.Unmarshal(rec.Body.Bytes(), &problem) != nil || problem.Type != "urn:sciedu:problem:"+tc.kind {
				t.Fatalf("unexpected conflict %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}
