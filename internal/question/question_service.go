package question

import (
	"context"
	"errors"
	"fmt"

	"sciedu-backend/internal/resourcecreate"

	databaseutil "github.com/NYCU-SDC/summer/pkg/database"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"
)

var errQuestionTransactionUnsupported = errors.New("question transaction unsupported")

// pgErrRestrictViolation is Postgres' SQLSTATE for an ON DELETE RESTRICT violation.
// It is distinct from 23503 (foreign_key_violation), which NO ACTION raises.
const pgErrRestrictViolation = "23001"

type QuestionRequest struct {
	Type    string
	Content string
}

type QuestionOptionRequest struct {
	Label   string
	Content string
}

type QuestionQuerier interface {
	ListQuestion(ctx context.Context) ([]Question, error)
	GetQuestion(ctx context.Context, id uuid.UUID) (Question, error)
	CreateQuestion(ctx context.Context, arg CreateQuestionParams) (Question, error)
	UpdateQuestion(ctx context.Context, arg UpdateQuestionParams) (Question, error)
	DeleteQuestion(ctx context.Context, id uuid.UUID) error
	LockAnswerQuestion(ctx context.Context, id uuid.UUID) (uuid.UUID, error)
	QuestionHasSubmissions(ctx context.Context, id uuid.UUID) (bool, error)
	QuestionHasPageBlocks(ctx context.Context, id uuid.UUID) (bool, error)
	LockQuestionCourses(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error)
	ReviseQuestionCourses(ctx context.Context, id uuid.UUID, locked []uuid.UUID) error
	QuestionHasCorrectAnswer(ctx context.Context, id uuid.UUID) (bool, error)
}

type QuestionTransactor interface {
	WithinTx(ctx context.Context, fn func(QuestionQuerier, OptionQuerier) error) error
}

type QuestionService struct {
	logger        *zap.Logger
	querier       QuestionQuerier
	optionService *OptionService
	transactor    QuestionTransactor
}

func NewQuestionService(querier QuestionQuerier, optionService *OptionService, logger *zap.Logger) *QuestionService {
	if logger == nil {
		logger = zap.NewNop()
	}

	return &QuestionService{
		logger:        logger,
		querier:       querier,
		optionService: optionService,
		transactor:    transactorFromQuerier(querier),
	}
}

func (s *QuestionService) List(ctx context.Context) ([]Question, error) {
	questions, err := s.querier.ListQuestion(ctx)
	if err != nil {
		return nil, databaseutil.WrapDBError(err, s.logger, "list questions")
	}
	return questions, nil
}

func (s *QuestionService) Get(ctx context.Context, id uuid.UUID) (Question, error) {
	question, err := s.querier.GetQuestion(ctx, id)
	if err != nil {
		return Question{}, databaseutil.WrapDBErrorWithKeyValue(err, "questions", "id", id.String(), s.logger, "get question")
	}
	return question, nil
}

func (s *QuestionService) Create(ctx context.Context, arg QuestionRequest) (Question, error) {
	question, err := s.querier.CreateQuestion(ctx, CreateQuestionParams(arg))
	if err != nil {
		return Question{}, databaseutil.WrapDBError(err, s.logger, "create question")
	}
	return question, nil
}

func (s *QuestionService) Update(ctx context.Context, id uuid.UUID, arg QuestionRequest) (Question, error) {
	question, err := s.querier.UpdateQuestion(ctx, UpdateQuestionParams{
		ID:      id,
		Type:    arg.Type,
		Content: arg.Content,
	})
	if err != nil {
		return Question{}, databaseutil.WrapDBErrorWithKeyValue(err, "questions", "id", id.String(), s.logger, "update question")
	}
	return question, nil
}

func (s *QuestionService) Delete(ctx context.Context, id uuid.UUID) error {
	err := s.withinTx(ctx, func(q QuestionQuerier, _ OptionQuerier) error {
		if err := s.lockQuestionWithoutSubmissions(ctx, q, id); err != nil {
			return err
		}
		linked, err := q.QuestionHasPageBlocks(ctx, id)
		if err != nil {
			return err
		}
		if linked {
			return errQuestionReferenced
		}
		return q.DeleteQuestion(ctx, id)
	})
	if errors.Is(err, errQuestionHasSubmissions) || errors.Is(err, errQuestionReferenced) {
		return err
	}
	// A question still referenced by a page block is protected by ON DELETE RESTRICT,
	// which Postgres reports as 23001 -- not the 23503 that summer knows about. This
	// has to be caught before WrapDBError buries it in an InternalServerError, which
	// has no Unwrap for errors.As to see through.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgErrRestrictViolation {
		return errQuestionReferenced
	}

	return databaseutil.WrapDBErrorWithKeyValue(err, "questions", "id", id.String(), s.logger, "delete question")
}

// Keep the lock through the mutation. Submission and correct-answer writes
// take this same lock. Check submissions in a separate statement after waiting.
func (s *QuestionService) lockQuestionWithoutSubmissions(ctx context.Context, q QuestionQuerier, id uuid.UUID) error {
	if _, err := q.LockAnswerQuestion(ctx, id); err != nil {
		return err
	}
	hasSubmissions, err := q.QuestionHasSubmissions(ctx, id)
	if err != nil {
		return err
	}
	if hasSubmissions {
		return errQuestionHasSubmissions
	}
	return nil
}

func (s *QuestionService) CreateWithOptions(ctx context.Context, arg QuestionRequest, options []QuestionOptionRequest) (Question, error) {
	if err := validateQuestionOptions(arg.Type, options); err != nil {
		return Question{}, err
	}

	var question Question
	err := s.withinTx(ctx, func(questionQuerier QuestionQuerier, optionQuerier OptionQuerier) error {
		txQuestionService := NewQuestionService(questionQuerier, NewOptionService(optionQuerier, s.logger), s.logger)
		var err error
		question, err = txQuestionService.createWithOptions(ctx, arg, options)
		return err
	})
	if err != nil {
		return Question{}, err
	}

	return question, nil
}

func (s *QuestionService) createWithOptions(ctx context.Context, arg QuestionRequest, options []QuestionOptionRequest) (Question, error) {
	created, err := s.Create(ctx, arg)
	if err != nil {
		return Question{}, err
	}
	if err := s.SyncQuestionOptions(ctx, created.ID, arg.Type, options, false); err != nil {
		return Question{}, err
	}
	return created, nil
}

func (s *QuestionService) createIdempotent(ctx context.Context, runner *resourcecreate.Runner, scope resourcecreate.Scope, arg QuestionRequest, options []QuestionOptionRequest) (resourcecreate.Response, error) {
	if err := validateQuestionOptions(arg.Type, options); err != nil {
		return resourcecreate.Response{}, err
	}
	payload := struct {
		Question QuestionRequest
		Options  []QuestionOptionRequest
	}{arg, options}

	return runner.Run(ctx, scope, payload, func(tx pgx.Tx) (resourcecreate.Response, error) {
		q := New(tx)
		service := NewQuestionService(q, NewOptionService(q, s.logger), s.logger)
		created, err := service.createWithOptions(ctx, arg, options)
		if err != nil {
			return resourcecreate.Response{}, err
		}
		response, err := service.buildQuestionResponse(ctx, created)
		if err != nil {
			return resourcecreate.Response{}, err
		}
		return resourcecreate.Created(response)
	})
}

func (s *QuestionService) UpdateWithOptions(ctx context.Context, id uuid.UUID, arg QuestionRequest, options []QuestionOptionRequest) (questionResponse, error) {
	if err := validateQuestionOptions(arg.Type, options); err != nil {
		return questionResponse{}, err
	}

	var response questionResponse
	err := s.withinTx(ctx, func(questionQuerier QuestionQuerier, optionQuerier OptionQuerier) error {
		txQuestionService := NewQuestionService(questionQuerier, NewOptionService(optionQuerier, s.logger), s.logger)
		courses, err := questionQuerier.LockQuestionCourses(ctx, id)
		if err != nil {
			return databaseutil.WrapDBError(err, s.logger, "lock courses referencing question")
		}
		if err := s.lockQuestionWithoutSubmissions(ctx, questionQuerier, id); err != nil {
			if errors.Is(err, errQuestionHasSubmissions) {
				return err
			}
			return databaseutil.WrapDBErrorWithKeyValue(err, "questions", "id", id.String(), s.logger, "lock question for update")
		}
		if err := questionQuerier.ReviseQuestionCourses(ctx, id, courses); err != nil {
			if errors.Is(err, errQuestionUpdateReferenced) {
				return err
			}
			return databaseutil.WrapDBError(err, s.logger, "check and revise courses referencing question")
		}
		current, err := txQuestionService.Get(ctx, id)
		if err != nil {
			return err
		}
		if current.Type != "TEXT" || arg.Type != "TEXT" {
			hasCorrectAnswer, err := questionQuerier.QuestionHasCorrectAnswer(ctx, id)
			if err != nil {
				return databaseutil.WrapDBError(err, s.logger, "check stored correct answer")
			}
			if hasCorrectAnswer {
				return errQuestionUpdateCorrectAnswer
			}
		}

		updated, err := txQuestionService.Update(ctx, id, arg)
		if err != nil {
			return err
		}

		if err := txQuestionService.SyncQuestionOptions(ctx, id, arg.Type, options, true); err != nil {
			return err
		}

		response, err = txQuestionService.buildQuestionResponse(ctx, updated)
		return err
	})
	if err != nil {
		return questionResponse{}, err
	}

	return response, nil
}

func (s *QuestionService) SyncQuestionOptions(ctx context.Context, questionID uuid.UUID, questionType string, options []QuestionOptionRequest, replace bool) error {
	if err := validateQuestionOptions(questionType, options); err != nil {
		return err
	}

	if replace || questionType == "TEXT" {
		existing, err := s.optionService.ListByQuestion(ctx, questionID)
		if err != nil {
			return err
		}
		for _, opt := range existing {
			if err := s.optionService.Delete(ctx, opt.ID); err != nil {
				return err
			}
		}
	}

	if questionType == "TEXT" {
		return nil
	}

	for _, opt := range options {
		if _, err := s.optionService.Create(ctx, OptionRequest{
			QuestionID: questionID,
			Label:      opt.Label,
			Content:    opt.Content,
		}); err != nil {
			return err
		}
	}

	return nil
}

func (s *QuestionService) ListOptionsByQuestion(ctx context.Context, questionID uuid.UUID) ([]Option, error) {
	return s.optionService.ListByQuestion(ctx, questionID)
}

func (s *QuestionService) withinTx(ctx context.Context, fn func(QuestionQuerier, OptionQuerier) error) error {
	if s.transactor == nil {
		return errQuestionTransactionUnsupported
	}
	return s.transactor.WithinTx(ctx, fn)
}

func validateQuestionOptions(questionType string, options []QuestionOptionRequest) error {
	switch questionType {
	case "TEXT":
		return nil
	case "CHOICE":
	default:
		return fmt.Errorf("%w: unsupported question type", errInvalidQuestionPayload)
	}

	if len(options) == 0 {
		return fmt.Errorf("%w: options are required for CHOICE question", errInvalidQuestionPayload)
	}

	seen := make(map[string]struct{}, len(options))
	for _, opt := range options {
		if _, ok := seen[opt.Label]; ok {
			return fmt.Errorf("%w: option labels must be unique", errInvalidQuestionPayload)
		}
		seen[opt.Label] = struct{}{}
	}

	return nil
}

func transactorFromQuerier(querier QuestionQuerier) QuestionTransactor {
	transactor, ok := querier.(QuestionTransactor)
	if !ok {
		return nil
	}
	return transactor
}
