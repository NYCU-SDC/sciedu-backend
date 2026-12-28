package content

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

type fakeMediaQuerier struct {
	createMediaContentFn   func(ctx context.Context, content string) (Content, error)
	createMediaContentArgs []string
	createTextContentFn    func(ctx context.Context, content string) (Content, error)
	createTextContentArgs  []string
	getMediaContentFn      func(ctx context.Context, id uuid.UUID) (Content, error)
	getTextContentFn       func(ctx context.Context, id uuid.UUID) (Content, error)
	getContentFn           func(ctx context.Context, id uuid.UUID) (Content, error)
	listTextContentsFn     func(ctx context.Context, arg ListTextContentsParams) ([]Content, error)
	countTextContentsFn    func(ctx context.Context) (int64, error)
	batchGetTextContentsFn func(ctx context.Context, ids []uuid.UUID) ([]Content, error)
	batchGetContentsFn     func(ctx context.Context, ids []uuid.UUID) ([]Content, error)
	markOrphanFn           func(ctx context.Context, id uuid.UUID) (string, error)
}

func (f *fakeMediaQuerier) CreateMediaContent(ctx context.Context, content string) (Content, error) {
	f.createMediaContentArgs = append(f.createMediaContentArgs, content)
	if f.createMediaContentFn != nil {
		return f.createMediaContentFn(ctx, content)
	}
	return Content{}, nil
}

func (f *fakeMediaQuerier) CreateTextContent(ctx context.Context, content string) (Content, error) {
	f.createTextContentArgs = append(f.createTextContentArgs, content)
	if f.createTextContentFn != nil {
		return f.createTextContentFn(ctx, content)
	}
	return Content{}, nil
}

func (f *fakeMediaQuerier) GetMediaContent(ctx context.Context, id uuid.UUID) (Content, error) {
	if f.getMediaContentFn != nil {
		return f.getMediaContentFn(ctx, id)
	}
	return Content{}, nil
}

func (f *fakeMediaQuerier) GetTextContent(ctx context.Context, id uuid.UUID) (Content, error) {
	if f.getTextContentFn != nil {
		return f.getTextContentFn(ctx, id)
	}
	return Content{}, nil
}

func (f *fakeMediaQuerier) GetContent(ctx context.Context, id uuid.UUID) (Content, error) {
	if f.getContentFn != nil {
		return f.getContentFn(ctx, id)
	}
	return Content{}, nil
}

func (f *fakeMediaQuerier) ListTextContents(ctx context.Context, arg ListTextContentsParams) ([]Content, error) {
	if f.listTextContentsFn != nil {
		return f.listTextContentsFn(ctx, arg)
	}
	return nil, nil
}

func (f *fakeMediaQuerier) CountTextContents(ctx context.Context) (int64, error) {
	if f.countTextContentsFn != nil {
		return f.countTextContentsFn(ctx)
	}
	return 0, nil
}

func (f *fakeMediaQuerier) BatchGetTextContents(ctx context.Context, ids []uuid.UUID) ([]Content, error) {
	if f.batchGetTextContentsFn != nil {
		return f.batchGetTextContentsFn(ctx, ids)
	}
	return nil, nil
}

func (f *fakeMediaQuerier) BatchGetContents(ctx context.Context, ids []uuid.UUID) ([]Content, error) {
	if f.batchGetContentsFn != nil {
		return f.batchGetContentsFn(ctx, ids)
	}
	return nil, nil
}

func (f *fakeMediaQuerier) CheckContentDeletion(ctx context.Context, id uuid.UUID) (string, error) {
	if f.markOrphanFn != nil {
		return f.markOrphanFn(ctx, id)
	}
	return "unverified", nil
}

func TestCreateMediaContent(t *testing.T) {
	tests := []struct {
		name       string
		raw        []byte
		file       string
		setup      func(q *fakeMediaQuerier)
		maxBytes   int64
		wantErr    error
		wantAnyErr bool
		assert     func(t *testing.T, root string, q *fakeMediaQuerier, got Content)
	}{
		{
			name: "success",
			raw:  []byte("hello world"),
			file: "photo.png",
			setup: func(q *fakeMediaQuerier) {
				q.createMediaContentFn = func(_ context.Context, storedPath string) (Content, error) {
					return Content{ID: uuid.New(), Type: "MEDIA", Content: storedPath}, nil
				}
			},
			assert: func(t *testing.T, _ string, q *fakeMediaQuerier, got Content) {
				t.Helper()
				if len(q.createMediaContentArgs) != 1 {
					t.Fatalf("expected exactly one db call, got %d", len(q.createMediaContentArgs))
				}
				storedPath := q.createMediaContentArgs[0]
				if filepath.Ext(storedPath) != ".png" {
					t.Fatalf("expected .png extension, got %s", filepath.Ext(storedPath))
				}
				fileContent, err := os.ReadFile(storedPath)
				if err != nil {
					t.Fatalf("read stored file: %v", err)
				}
				if string(fileContent) != "hello world" {
					t.Fatalf("stored file content mismatch: got %q", string(fileContent))
				}
				if got.Content != storedPath {
					t.Fatalf("expected content path %q, got %q", storedPath, got.Content)
				}
			},
		},
		{
			name:       "db error cleans up file",
			raw:        []byte("payload"),
			file:       "x.txt",
			wantAnyErr: true,
			setup: func(q *fakeMediaQuerier) {
				q.createMediaContentFn = func(_ context.Context, _ string) (Content, error) {
					return Content{}, errors.New("db boom")
				}
			},
			assert: func(t *testing.T, root string, _ *fakeMediaQuerier, _ Content) {
				t.Helper()
				entries, err := os.ReadDir(root)
				if err != nil {
					t.Fatalf("read media root: %v", err)
				}
				if len(entries) != 0 {
					t.Fatalf("expected cleanup on DB error, found %d files", len(entries))
				}
			},
		},
		{
			name:    "empty payload",
			raw:     nil,
			file:    "x.txt",
			wantErr: errEmptyMediaContent,
		},
		{
			name:     "oversized payload cleans up file",
			raw:      []byte("payload"),
			file:     "x.txt",
			maxBytes: 4,
			wantErr:  errMediaContentTooLarge,
			assert: func(t *testing.T, root string, q *fakeMediaQuerier, _ Content) {
				t.Helper()
				if len(q.createMediaContentArgs) != 0 {
					t.Fatalf("expected no db call, got %d", len(q.createMediaContentArgs))
				}
				entries, err := os.ReadDir(root)
				if err != nil {
					t.Fatalf("read media root: %v", err)
				}
				if len(entries) != 0 {
					t.Fatalf("expected cleanup on oversized upload, found %d files", len(entries))
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			q := &fakeMediaQuerier{}
			if tt.setup != nil {
				tt.setup(q)
			}
			svc := NewService(q, zap.NewNop())

			got, err := svc.CreateMediaContent(context.Background(), MediaUploadRequest{
				Content:  bytes.NewReader(tt.raw),
				Filename: tt.file,
				Dir:      root,
				MaxBytes: tt.maxBytes,
			})
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("expected error %v, got %v", tt.wantErr, err)
				}
			} else if tt.wantAnyErr {
				if err == nil {
					t.Fatalf("expected an error, got nil")
				}
			} else if err != nil {
				t.Fatalf("CreateMediaContent error: %v", err)
			}

			if tt.assert != nil {
				tt.assert(t, root, q, got)
			}
		})
	}
}

func TestCreateTextContent(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		setup     func(q *fakeMediaQuerier)
		wantErr   error
		wantSaved string
	}{
		{
			name:    "empty text",
			input:   "",
			wantErr: errEmptyTextContent,
		},
		{
			name:  "preserves markdown whitespace",
			input: "  hello  ",
			setup: func(q *fakeMediaQuerier) {
				q.createTextContentFn = func(_ context.Context, content string) (Content, error) {
					return Content{ID: uuid.New(), Type: "TEXT", Content: content}, nil
				}
			},
			wantSaved: "  hello  ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := &fakeMediaQuerier{}
			if tt.setup != nil {
				tt.setup(q)
			}
			svc := NewService(q, zap.NewNop())

			_, err := svc.CreateTextContent(context.Background(), tt.input)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("expected error %v, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("CreateTextContent error: %v", err)
			}
			if len(q.createTextContentArgs) != 1 || q.createTextContentArgs[0] != tt.wantSaved {
				t.Fatalf("expected saved text %q, got %v", tt.wantSaved, q.createTextContentArgs)
			}
		})
	}
}

func TestListTextContents(t *testing.T) {
	tests := []struct {
		name           string
		page           int32
		pageSize       int32
		totalItems     int64
		wantLimit      int32
		wantOffset     int32
		wantTotalPages int32
		wantHasNext    bool
		skipList       bool
		wantErr        bool
	}{
		{
			name:           "first page",
			page:           defaultPage,
			pageSize:       defaultPageSize,
			totalItems:     35,
			wantLimit:      defaultPageSize,
			wantOffset:     0,
			wantTotalPages: 2,
			wantHasNext:    true,
		},
		{
			name:           "maximum page size",
			page:           2,
			pageSize:       maxPageSize,
			totalItems:     350,
			wantLimit:      maxPageSize,
			wantOffset:     maxPageSize,
			wantTotalPages: 4,
			wantHasNext:    true,
		},
		{name: "offset beyond SQL range", page: math.MaxInt32, pageSize: 100, totalItems: math.MaxInt32, wantTotalPages: 21_474_837, skipList: true},
		{name: "count beyond response range", page: 1, pageSize: 1, totalItems: int64(math.MaxInt32) + 1, skipList: true, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := &fakeMediaQuerier{
				countTextContentsFn: func(context.Context) (int64, error) {
					return tt.totalItems, nil
				},
				listTextContentsFn: func(_ context.Context, arg ListTextContentsParams) ([]Content, error) {
					if tt.skipList {
						t.Fatal("unexpected list query")
					}
					if arg.Limit != tt.wantLimit {
						t.Fatalf("expected limit %d, got %d", tt.wantLimit, arg.Limit)
					}
					if arg.Offset != tt.wantOffset {
						t.Fatalf("expected offset %d, got %d", tt.wantOffset, arg.Offset)
					}
					return []Content{}, nil
				},
			}
			svc := NewService(q, zap.NewNop())

			page, err := svc.ListTextContents(context.Background(), tt.page, tt.pageSize)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected pagination error")
				}
				return
			}
			if err != nil {
				t.Fatalf("ListTextContents error: %v", err)
			}
			if page.TotalPages != tt.wantTotalPages {
				t.Fatalf("expected totalPages %d, got %d", tt.wantTotalPages, page.TotalPages)
			}
			if page.HasNextPage != tt.wantHasNext {
				t.Fatalf("expected hasNextPage %t, got %t", tt.wantHasNext, page.HasNextPage)
			}
		})
	}
}

func TestContentDeletionDoesNotAuthorizeCollection(t *testing.T) {
	for _, tt := range []struct {
		outcome  string
		queryErr error
		want     error
	}{
		{outcome: "referenced", want: errContentReferenced},
		{outcome: "unverified", want: errContentDeletionUnverified},
		{outcome: "missing"},
		{queryErr: errors.New("database unavailable")},
		{outcome: "unknown"},
	} {
		t.Run(tt.outcome, func(t *testing.T) {
			id := uuid.New()
			queries := &fakeMediaQuerier{markOrphanFn: func(_ context.Context, got uuid.UUID) (string, error) {
				if got != id {
					t.Fatalf("candidate query used %v, want %v", got, id)
				}
				return tt.outcome, tt.queryErr
			}}
			err := NewService(queries, nil).DeleteContent(t.Context(), id)
			if err == nil {
				t.Fatal("deletion unexpectedly succeeded without authoritative reference checks")
			}
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}
