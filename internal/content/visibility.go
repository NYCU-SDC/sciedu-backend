package content

import (
	"context"
	"errors"

	"sciedu-backend/internal/auth"

	databaseutil "github.com/NYCU-SDC/summer/pkg/database"
	handlerutil "github.com/NYCU-SDC/summer/pkg/handler"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

type VisibleResources struct {
	contextTexts ContextTextRelationSQL
	q            *Queries
	access       auth.ResourceVisibility
	logger       *zap.Logger
}

func NewVisibleResources(q *Queries, access auth.ResourceVisibility, logger *zap.Logger) *VisibleResources {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &VisibleResources{q: q, access: access, logger: logger, contextTexts: "SELECT page_id, text_content_id FROM page_context_texts"}
}

func (h *Handler) WithVisibility(reads *VisibleResources) *Handler {
	h.reads = reads
	return h
}

func (v *VisibleResources) get(ctx context.Context, id uuid.UUID, kind string) (Content, error) {
	scope, err := v.access.Resolve(ctx)
	if err != nil {
		return Content{}, err
	}
	if !scope.Management && scope.Experiment == uuid.Nil {
		return Content{}, handlerutil.NewNotFoundError("contents", "id", id.String(), "content not found")
	}
	if kind == "TEXT" {
		item, err := v.selectText(ctx, scope, id)
		return item, databaseutil.WrapDBErrorWithKeyValue(err, "contents", "id", id.String(), v.logger, "get visible text")
	}
	item, err := v.q.VisibleContent(ctx, VisibleContentParams{
		ID: id, ContentType: kind, ActorID: scope.Actor, Management: scope.Management, ExperimentID: scope.Experiment,
	})
	if err != nil {
		return Content{}, databaseutil.WrapDBErrorWithKeyValue(err, "contents", "id", id.String(), v.logger, "get visible content")
	}
	if kind == "MEDIA" {
		retired, err := v.q.isMediaRetired(ctx, id)
		if err != nil {
			return Content{}, databaseutil.WrapDBError(err, v.logger, "check media retirement")
		}
		if retired {
			return Content{}, handlerutil.NewNotFoundError("contents", "id", id.String(), "content not found")
		}
	}
	return item, nil
}

// CheckReference applies the same ownership rules before a new PageBlock can
// turn a staged resource into a shared resource.
func (v *VisibleResources) CheckReference(ctx context.Context, id uuid.UUID, kind string) error {
	_, err := v.get(ctx, id, kind)
	return err
}

func (v *VisibleResources) GetTextContent(ctx context.Context, id uuid.UUID) (Content, error) {
	return v.get(ctx, id, "TEXT")
}

func (v *VisibleResources) MediaDownload(ctx context.Context, id uuid.UUID) (mediaDownload, error) {
	item, err := v.get(ctx, id, "MEDIA")
	if err != nil {
		return mediaDownload{}, err
	}
	image, err := v.q.GetMaterialImage(ctx, id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return mediaDownload{}, databaseutil.WrapDBError(err, v.logger, "get material image metadata")
	}
	return mediaDownload{path: item.Content, mimeType: image.MimeType}, nil
}

func (v *VisibleResources) BatchGetTextContents(ctx context.Context, ids []uuid.UUID) ([]Content, error) {
	scope, err := v.access.Resolve(ctx)
	if err != nil {
		return nil, err
	}
	if !scope.Management && scope.Experiment == uuid.Nil {
		return nil, missingTextBatch()
	}
	items, err := v.selectTexts(ctx, scope, " AND c.id = ANY($4::uuid[]) ORDER BY array_position($4::uuid[], c.id)", ids)
	if err != nil {
		return nil, databaseutil.WrapDBError(err, v.logger, "batch get visible texts")
	}
	// Preserve partial results without disclosing which IDs exist outside the scope.
	if len(items) == 0 {
		return nil, missingTextBatch()
	}
	return items, nil
}

func missingTextBatch() error {
	return handlerutil.NewNotFoundError("contents", "ids", "", "no visible text resources found")
}

func (v *VisibleResources) ListTextContents(ctx context.Context, page, size int32) (TextPage, error) {
	scope, err := v.access.Resolve(ctx)
	if err != nil {
		return TextPage{}, err
	}
	if !scope.Management && scope.Experiment == uuid.Nil {
		return TextPage{CurrentPage: page, PageSize: size}, nil
	}
	return listTextPage(ctx, page, size, v.logger,
		func(ctx context.Context) (int64, error) {
			var count int64
			err := v.q.db.QueryRow(ctx, "SELECT count(*)"+v.textPredicate(), scope.Management, scope.Actor, scope.Experiment).Scan(&count)
			return count, err
		}, func(ctx context.Context, params ListTextContentsParams) ([]Content, error) {
			return v.selectTexts(ctx, scope, " ORDER BY c.id LIMIT $4 OFFSET $5", params.Limit, params.Offset)
		})
}
