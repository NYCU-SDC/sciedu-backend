package course

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"sciedu-backend/internal/auth"
	"sciedu-backend/internal/materials"
	"sciedu-backend/internal/resourcecreate"

	databaseutil "github.com/NYCU-SDC/summer/pkg/database"
	handlerutil "github.com/NYCU-SDC/summer/pkg/handler"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

const (
	maxCourseCodeLength        = 100
	maxCourseTitleLength       = 200
	maxCourseDescriptionLength = 4000
)

type Repository interface {
	Create(ctx context.Context, params CreateParams) (Record, error)
	List(ctx context.Context, params ListParams) ([]Record, error)
	Count(ctx context.Context, filter ListFilter) (int64, error)
	ByID(ctx context.Context, id uuid.UUID) (Record, error)
	Update(ctx context.Context, params UpdateParams) (Record, error)
	UpdateStatus(ctx context.Context, id uuid.UUID, status CourseStatus, expectedRevision *int64) (Record, error)
}

type StudentCourseDecision struct {
	Course  Record
	Allowed bool
}

// StudentCourseAccessChecker returns the course and the student's access
// decision from one database statement so both use the same snapshot.
type StudentCourseAccessChecker interface {
	CourseForStudent(ctx context.Context, studentID, courseID uuid.UUID) (StudentCourseDecision, error)
}

type ListInput struct {
	Page     int32
	PageSize int32
	Status   *CourseStatus
	Search   *string
}

type CoursePage struct {
	Items       []Record
	TotalPages  int32
	TotalItems  int32
	CurrentPage int32
	PageSize    int32
	HasNextPage bool
}

type Service struct {
	logger        *zap.Logger
	repo          Repository
	roles         auth.RoleQuerier
	studentAccess StudentCourseAccessChecker
}

func NewService(repo Repository, roles auth.RoleQuerier, studentAccess StudentCourseAccessChecker, logger *zap.Logger) *Service {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Service{repo: repo, roles: roles, studentAccess: studentAccess, logger: logger}
}

func (s *Service) List(ctx context.Context, input ListInput) (CoursePage, error) {
	if input.Page < 1 || input.PageSize < 1 || input.PageSize > maxPageSize {
		return CoursePage{}, fmt.Errorf("%w: page must be positive and pageSize must be between 1 and %d", errInvalidCoursePayload, maxPageSize)
	}
	if input.Status != nil && !validCourseStatus(*input.Status) {
		return CoursePage{}, fmt.Errorf("%w: unknown course status", errInvalidCoursePayload)
	}
	if input.Search != nil && (utf8.RuneCountInString(*input.Search) < 1 || utf8.RuneCountInString(*input.Search) > maxCourseTitleLength) {
		return CoursePage{}, fmt.Errorf("%w: search must be between 1 and %d characters", errInvalidCoursePayload, maxCourseTitleLength)
	}
	offset := (int64(input.Page) - 1) * int64(input.PageSize)
	if offset > math.MaxInt32 {
		return CoursePage{}, fmt.Errorf("%w: page offset is too large", errInvalidCoursePayload)
	}

	filter := ListFilter{Status: input.Status, Search: input.Search}
	items, err := s.repo.List(ctx, ListParams{
		ListFilter: filter,
		Limit:      input.PageSize,
		Offset:     int32(offset),
	})
	if err != nil {
		return CoursePage{}, databaseutil.WrapDBError(err, s.logger, "list courses")
	}

	total, err := s.repo.Count(ctx, filter)
	if err != nil {
		return CoursePage{}, databaseutil.WrapDBError(err, s.logger, "count courses")
	}
	if total > math.MaxInt32 {
		return CoursePage{}, fmt.Errorf("%w: course count exceeds the supported range", errInvalidCoursePayload)
	}

	var totalPages int32
	if total > 0 {
		totalPages = int32((total + int64(input.PageSize) - 1) / int64(input.PageSize))
	}

	return CoursePage{
		Items:       items,
		TotalPages:  totalPages,
		TotalItems:  int32(total),
		CurrentPage: input.Page,
		PageSize:    input.PageSize,
		HasNextPage: input.Page < totalPages,
	}, nil
}

func (s *Service) Create(ctx context.Context, params CreateParams) (Record, error) {
	if err := validateCourseMetadata(params.Code, params.Title, params.Description); err != nil {
		return Record{}, err
	}

	record, err := s.repo.Create(ctx, params)
	if err != nil {
		return Record{}, databaseutil.WrapDBError(err, s.logger, "create course")
	}
	return record, nil
}

func (s *Service) ByID(ctx context.Context, id uuid.UUID) (Record, error) {
	record, err := s.repo.ByID(ctx, id)
	if err != nil {
		return Record{}, databaseutil.WrapDBErrorWithKeyValue(err, "courses", "id", id.String(), s.logger, "get course")
	}
	return record, nil
}

func (s *Service) ByIDForActor(ctx context.Context, actorID, courseID uuid.UUID) (Record, error) {
	if s.roles == nil {
		return Record{}, errors.New("course role querier is unavailable")
	}

	roles, err := s.roles.ActiveUserRoles(ctx, actorID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Record{}, handlerutil.ErrUnauthorized
		}
		return Record{}, databaseutil.WrapDBError(err, s.logger, "get course actor roles")
	}

	if hasCourseRole(roles, auth.EXPERIMENTER) || hasCourseRole(roles, auth.ADMIN) {
		return s.ByID(ctx, courseID)
	}
	if !hasCourseRole(roles, auth.STUDENT) {
		return Record{}, handlerutil.ErrForbidden
	}
	if s.studentAccess == nil {
		return Record{}, errors.New("student course access checker is unavailable")
	}

	decision, err := s.studentAccess.CourseForStudent(ctx, actorID, courseID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Record{}, databaseutil.WrapDBErrorWithKeyValue(err, "courses", "id", courseID.String(), s.logger, "get course for student")
		}
		return Record{}, fmt.Errorf("check student course access: %w", err)
	}
	if !decision.Allowed {
		return Record{}, handlerutil.ErrForbidden
	}
	return decision.Course, nil
}

func (s *Service) Update(ctx context.Context, params UpdateParams) (Record, error) {
	if err := validateCourseMetadata(params.Code, params.Title, params.Description); err != nil {
		return Record{}, err
	}

	record, err := s.repo.Update(ctx, params)
	if err != nil {
		if errors.Is(err, ErrEditorDocumentRequired) || errors.Is(err, materials.ErrCourseNotEditable) {
			return Record{}, err
		}
		return Record{}, databaseutil.WrapDBErrorWithKeyValue(err, "courses", "id", params.ID.String(), s.logger, "update course")
	}
	return record, nil
}

func (s *Service) UpdateStatus(ctx context.Context, id uuid.UUID, status CourseStatus, expectedRevision *int64) (Record, error) {
	if !validCourseStatus(status) {
		return Record{}, fmt.Errorf("%w: unknown course status", errInvalidCoursePayload)
	}

	if expectedRevision != nil && *expectedRevision < 1 {
		return Record{}, fmt.Errorf("%w: invalid expectedRevision", errInvalidCoursePayload)
	}
	record, err := s.repo.UpdateStatus(ctx, id, status, expectedRevision)
	if errors.Is(err, materials.ErrRevisionConflict) {
		return Record{}, err
	}
	if errors.Is(err, ErrEditorDocumentRequired) {
		return Record{}, err
	}
	if err != nil {
		return Record{}, databaseutil.WrapDBErrorWithKeyValue(err, "courses", "id", id.String(), s.logger, "update course status")
	}
	return record, nil
}

func validateCourseMetadata(code, title string, description *string) error {
	if strings.TrimSpace(code) == "" || utf8.RuneCountInString(code) > maxCourseCodeLength {
		return fmt.Errorf("%w: code must be between 1 and %d characters", errInvalidCoursePayload, maxCourseCodeLength)
	}
	if strings.TrimSpace(title) == "" || utf8.RuneCountInString(title) > maxCourseTitleLength {
		return fmt.Errorf("%w: title must be between 1 and %d characters", errInvalidCoursePayload, maxCourseTitleLength)
	}
	if description != nil && utf8.RuneCountInString(*description) > maxCourseDescriptionLength {
		return fmt.Errorf("%w: description must be at most %d characters", errInvalidCoursePayload, maxCourseDescriptionLength)
	}
	return nil
}

func validCourseStatus(status CourseStatus) bool {
	switch status {
	case CourseStatusDRAFT, CourseStatusPUBLISHED, CourseStatusARCHIVED:
		return true
	default:
		return false
	}
}

func hasCourseRole(roles []auth.Role, want auth.Role) bool {
	for _, role := range roles {
		if role == want {
			return true
		}
	}
	return false
}

func (s *Service) createIdempotent(ctx context.Context, runner *resourcecreate.Runner, scope resourcecreate.Scope, params CreateParams) (resourcecreate.Response, error) {
	return runner.Run(ctx, scope, params, func(tx pgx.Tx) (resourcecreate.Response, error) {
		svc := NewService(&Store{queries: New(tx)}, nil, nil, s.logger)
		record, err := svc.Create(ctx, params)
		if err != nil {
			return resourcecreate.Response{}, err
		}
		return resourcecreate.Created(responseFor(record, nil))
	})
}
