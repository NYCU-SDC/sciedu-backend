package question

import (
	"context"
	"encoding/json"
	"fmt"

	"sciedu-backend/internal/auth"

	databaseutil "github.com/NYCU-SDC/summer/pkg/database"
	handlerutil "github.com/NYCU-SDC/summer/pkg/handler"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"go.uber.org/zap"
)

type questionReader interface {
	readProjections(context.Context, pgtype.UUID) ([]questionResponse, error)
}

type visibleQuestions struct {
	q      *Queries
	access auth.ResourceVisibility
	logger *zap.Logger
}

func (h *Handler) WithVisibility(q *Queries, access auth.ResourceVisibility) *Handler {
	h.reads = visibleQuestions{q: q, access: access, logger: h.questionService.logger}
	return h
}

func (v visibleQuestions) readProjections(ctx context.Context, id pgtype.UUID) ([]questionResponse, error) {
	scope, err := v.access.Resolve(ctx)
	if err != nil {
		return nil, err
	}
	if !scope.Management && scope.Experiment == uuid.Nil {
		return []questionResponse{}, nil
	}
	rows, err := v.q.ReadVisibleQuestionProjections(ctx, ReadVisibleQuestionProjectionsParams{
		ID: id, Management: scope.Management, ActorID: scope.Actor, ExperimentID: scope.Experiment,
	})
	if err != nil {
		return nil, databaseutil.WrapDBError(err, v.logger, "read visible question projections")
	}
	items := make([]questionResponse, 0, len(rows))
	for _, row := range rows {
		item := questionResponse{ID: row.ID, Type: row.Type, Content: row.Content}
		if row.Type == "CHOICE" {
			if err := json.Unmarshal(row.Options, &item.Options); err != nil {
				return nil, fmt.Errorf("decode question options: %w", err)
			}
		}
		items = append(items, item)
	}
	return items, nil
}

func missingQuestion(id uuid.UUID) error {
	return handlerutil.NewNotFoundError("questions", "id", id.String(), "question not found")
}
