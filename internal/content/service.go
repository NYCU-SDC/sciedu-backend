package content

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sciedu-backend/internal/resourcecreate"

	databaseutil "github.com/NYCU-SDC/summer/pkg/database"
	handlerutil "github.com/NYCU-SDC/summer/pkg/handler"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"go.uber.org/zap"
)

const defaultMediaDir = "contents"

const (
	defaultPage     int32 = 1
	defaultPageSize int32 = 20
	maxPageSize     int32 = 100
)

var errEmptyMediaContent = errors.New("media content is empty")
var errEmptyTextContent = errors.New("text content is empty")

type Querier interface {
	CreateMediaContent(ctx context.Context, content string) (Content, error)
	CreateTextContent(ctx context.Context, content string) (Content, error)
	GetMediaContent(ctx context.Context, id uuid.UUID) (Content, error)
	GetTextContent(ctx context.Context, id uuid.UUID) (Content, error)
	GetContent(ctx context.Context, id uuid.UUID) (Content, error)
	ListTextContents(ctx context.Context, arg ListTextContentsParams) ([]Content, error)
	CountTextContents(ctx context.Context) (int64, error)
	BatchGetTextContents(ctx context.Context, ids []uuid.UUID) ([]Content, error)
	BatchGetContents(ctx context.Context, ids []uuid.UUID) ([]Content, error)
	CheckContentDeletion(ctx context.Context, id uuid.UUID) (string, error)
}

type Service struct {
	lifecycle *ResourceLifecycle
	logger    *zap.Logger
	querier   Querier
}

type TextPage struct {
	Items       []Content
	TotalPages  int32
	TotalItems  int32
	CurrentPage int32
	PageSize    int32
	HasNextPage bool
}

type MediaUploadRequest struct {
	spool    *os.File
	Content  io.Reader
	Filename string
	Dir      string
	MaxBytes int64
}

func NewService(querier Querier, logger *zap.Logger) *Service {
	if logger == nil {
		logger = zap.NewNop()
	}

	return &Service{
		logger:  logger,
		querier: querier,
	}
}

func (s *Service) CreateTextContent(ctx context.Context, content string) (Content, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return Content{}, errEmptyTextContent
	}

	item, err := s.querier.CreateTextContent(ctx, content)
	if err != nil {
		return Content{}, databaseutil.WrapDBError(err, s.logger, "create text content")
	}

	return item, nil
}

func (s *Service) createOwnedText(ctx context.Context, runner *resourcecreate.Runner, scope resourcecreate.Scope, text string) (resourcecreate.Response, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return resourcecreate.Response{}, fmt.Errorf("%w: %w", errInvalidContentPayload, errEmptyTextContent)
	}
	return runner.Run(ctx, scope, text, func(tx pgx.Tx) (resourcecreate.Response, error) {
		item, err := New(tx).CreateOwnedTextContent(ctx, CreateOwnedTextContentParams{
			Content: text, CreatorID: pgtype.UUID{Bytes: scope.Actor, Valid: true},
		})
		if err != nil {
			return resourcecreate.Response{}, databaseutil.WrapDBError(err, s.logger, "create text content")
		}
		return resourcecreate.Created(contentResponse{ID: item.ID, Type: enumToString(item.Type), Content: item.Content})
	})
}

func (s *Service) CreateMediaContent(ctx context.Context, upload MediaUploadRequest) (Content, error) {
	staged, err := stageMedia(upload)
	if err != nil {
		return Content{}, err
	}
	defer s.removeUploadFile(staged.tempPath)
	if err := staged.publish(); err != nil {
		if staged.published {
			s.removeUploadFile(staged.finalPath)
		}
		return Content{}, err
	}
	item, err := s.querier.CreateMediaContent(ctx, toStoredPath(staged.finalPath))
	if err != nil {
		s.removeUploadFile(staged.finalPath)
		return Content{}, databaseutil.WrapDBError(err, s.logger, "create media content")
	}
	return item, nil
}

func (s *Service) GetTextContent(ctx context.Context, id uuid.UUID) (Content, error) {
	item, err := s.querier.GetTextContent(ctx, id)
	if err != nil {
		return Content{}, databaseutil.WrapDBErrorWithKeyValue(err, "contents", "id", id.String(),
			s.logger, "get text content")
	}
	return item, nil
}

func (s *Service) GetMediaContent(ctx context.Context, id uuid.UUID) (Content, error) {
	item, err := s.querier.GetMediaContent(ctx, id)
	if err != nil {
		return Content{}, databaseutil.WrapDBErrorWithKeyValue(err, "contents", "id", id.String(),
			s.logger, "get media content")
	}
	return item, nil
}

func (s *Service) GetContent(ctx context.Context, id uuid.UUID) (Content, error) {
	item, err := s.querier.GetContent(ctx, id)
	if err != nil {
		return Content{}, databaseutil.WrapDBErrorWithKeyValue(err, "contents", "id", id.String(),
			s.logger, "get content")
	}
	return item, nil
}

func (s *Service) BatchGetTextContents(ctx context.Context, ids []uuid.UUID) ([]Content, error) {
	if len(ids) == 0 {
		return []Content{}, nil
	}

	items, err := s.querier.BatchGetTextContents(ctx, ids)
	if err != nil {
		return nil, databaseutil.WrapDBError(err, s.logger, "batch get text contents")
	}
	return items, nil
}

func (s *Service) BatchGetContents(ctx context.Context, ids []uuid.UUID) ([]Content, error) {
	if len(ids) == 0 {
		return []Content{}, nil
	}

	items, err := s.querier.BatchGetContents(ctx, ids)
	if err != nil {
		return nil, databaseutil.WrapDBError(err, s.logger, "batch get contents")
	}
	return items, nil
}

func (s *Service) ListTextContents(ctx context.Context, page, pageSize int32) (TextPage, error) {
	return listTextPage(ctx, page, pageSize, s.logger, s.querier.CountTextContents, s.querier.ListTextContents)
}

func listTextPage(ctx context.Context, page, pageSize int32, logger *zap.Logger,
	count func(context.Context) (int64, error), list func(context.Context, ListTextContentsParams) ([]Content, error),
) (TextPage, error) {
	offset, err := textPageOffset(page, pageSize)
	if err != nil {
		return TextPage{}, err
	}

	totalItems, err := count(ctx)
	if err != nil {
		return TextPage{}, databaseutil.WrapDBError(err, logger, "count text contents")
	}

	if totalItems < 0 || totalItems > math.MaxInt32 {
		return TextPage{}, fmt.Errorf("text content count exceeds the pagination response range: %d", totalItems)
	}

	var items []Content
	// The query accepts an int32 offset. Larger valid offsets are necessarily
	// past the end of any collection whose count fits the response schema.
	if offset <= math.MaxInt32 {
		items, err = list(ctx, ListTextContentsParams{
			Limit:  pageSize,
			Offset: int32(offset),
		})
		if err != nil {
			return TextPage{}, databaseutil.WrapDBError(err, logger, "list text contents")
		}
	}
	totalPages := int32((totalItems + int64(pageSize) - 1) / int64(pageSize))

	return TextPage{
		Items:       items,
		TotalPages:  totalPages,
		TotalItems:  int32(totalItems),
		CurrentPage: page,
		PageSize:    pageSize,
		HasNextPage: page < totalPages,
	}, nil
}

func (s *Service) DeleteContent(ctx context.Context, id uuid.UUID) error {
	outcome, err := s.querier.CheckContentDeletion(ctx, id)
	if err == nil && outcome == "unverified" && s.lifecycle != nil {
		outcome, err = s.lifecycle.retireText(ctx, id, time.Now())
	}
	if err != nil {
		return databaseutil.WrapDBErrorWithKeyValue(err, "contents", "id", id.String(), s.logger, "check content deletion")
	}
	switch outcome {
	case "retired":
		return nil
	case "missing":
		return handlerutil.NewNotFoundError("contents", "id", id.String(), "content not found")
	case "referenced":
		return errContentReferenced
	case "unverified":
		return errContentDeletionUnverified
	default:
		return fmt.Errorf("unknown content orphan candidate result %q", outcome)
	}
}

func textPageOffset(page, pageSize int32) (int64, error) {
	if page < 1 {
		return 0, fmt.Errorf("%w: page must be at least 1", errInvalidContentPayload)
	}
	if pageSize < 1 || pageSize > maxPageSize {
		return 0, fmt.Errorf("%w: pageSize must be between 1 and %d", errInvalidContentPayload, maxPageSize)
	}
	return (int64(page) - 1) * int64(pageSize), nil
}

func sanitizeExt(ext string) string {
	ext = strings.TrimSpace(strings.ToLower(ext))
	if ext == "" {
		return ".bin"
	}
	if strings.Contains(ext, string(filepath.Separator)) {
		return ".bin"
	}
	if !strings.HasPrefix(ext, ".") {
		return ".bin"
	}
	return ext
}

func toStoredPath(path string) string {
	slashPath := filepath.ToSlash(filepath.Clean(path))
	if filepath.IsAbs(path) {
		return slashPath
	}
	return "./" + strings.TrimPrefix(slashPath, "./")
}
