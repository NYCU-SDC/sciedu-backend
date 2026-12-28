package chat

import (
	"context"
	"errors"
	"strings"

	handlerutil "github.com/NYCU-SDC/summer/pkg/handler"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type courseError string

const (
	readOnly           courseError = "COURSE_CHAT_READ_ONLY"
	presetUnavailable  courseError = "COURSE_CHAT_PRESET_UNAVAILABLE"
	serviceUnavailable courseError = "CHAT_SERVICE_UNAVAILABLE"
	catalogUnavailable courseError = "PRESET_CATALOG_UNAVAILABLE"
)

func (e courseError) Error() string { return strings.ToLower(strings.ReplaceAll(string(e), "_", " ")) }
func streamCode(err error) string {
	var kind courseError
	if errors.As(err, &kind) {
		return string(kind)
	}
	return "stream_error"
}

type Preset struct {
	ID          string `json:"id"`
	Description string `json:"description"`
}

func (s *ChatService) Presets(ctx context.Context) ([]Preset, error) { return s.provider.Presets(ctx) }

type CourseContext struct {
	ExperimentID uuid.UUID `json:"experimentId"`
	CourseID     uuid.UUID `json:"courseId"`
	PageID       uuid.UUID `json:"pageId"`
}

func (c CourseContext) valid() bool {
	return c.ExperimentID != uuid.Nil && c.CourseID != uuid.Nil && c.PageID != uuid.Nil
}

type chatDB interface {
	Begin(context.Context) (pgx.Tx, error)
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

func requireStudent(ctx context.Context, q *Queries, user uuid.UUID) error {
	ok, err := q.ChatUserIsStudent(ctx, user)
	if err != nil {
		return err
	}
	if !ok {
		return handlerutil.ErrForbidden
	}
	return nil
}
func scopeError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return handlerutil.ErrNotFound
	}
	return err
}
func pageSettings(ctx context.Context, q *Queries, user uuid.UUID, c CourseContext) (ChatPageSettingsRow, error) {
	settings, err := q.ChatPageSettings(ctx, ChatPageSettingsParams{UserID: user, ExperimentID: c.ExperimentID, CourseID: c.CourseID, PageID: c.PageID})
	return settings, scopeError(err)
}
func (s *ChatService) CourseChat(ctx context.Context, user uuid.UUID, c CourseContext, create bool) (*uuid.UUID, bool, error) {
	var id *uuid.UUID
	var created bool
	var options pgx.TxOptions
	if !create {
		options = pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	}
	err := pgx.BeginTxFunc(ctx, s.db, options, func(tx pgx.Tx) error {
		q := New(tx)
		if err := requireStudent(ctx, q, user); err != nil {
			return err
		}
		exp, err := chatExperiment(ctx, q, c.ExperimentID, create)
		if err != nil {
			return scopeError(err)
		}
		existing, err := q.CourseChatBinding(ctx, CourseChatBindingParams{UserID: user, ExperimentID: c.ExperimentID, CourseID: c.CourseID, PageID: c.PageID})
		if err == nil {
			id = &existing
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if exp.Status == ExperimentStatusCOMPLETED || exp.Status == ExperimentStatusARCHIVED {
			if id == nil {
				visible, err := q.ChatCourseVisible(ctx, ChatCourseVisibleParams{UserID: user, ExperimentID: c.ExperimentID, CourseID: c.CourseID, ID: c.PageID})
				if err != nil {
					return err
				}
				if !visible {
					return handlerutil.ErrNotFound
				}
			}
			if create {
				return readOnly
			}
			return nil
		}
		if !exp.Writable {
			return handlerutil.ErrNotFound
		}
		if _, err := pageSettings(ctx, q, user, c); err != nil {
			return err
		}
		if id != nil || !create {
			return nil
		}
		chat, err := q.CreateChat(ctx, CreateChatParams{UserID: user})
		if err != nil {
			return err
		}
		if err = q.BindCourseChat(ctx, BindCourseChatParams{ChatID: chat.ID, UserID: user, ExperimentID: c.ExperimentID, CourseID: c.CourseID, PageID: c.PageID}); err != nil {
			return err
		}
		id = &chat.ID
		created = true
		return nil
	})
	return id, created, err
}

func chatExperiment(ctx context.Context, q *Queries, id uuid.UUID, lock bool) (ReadChatExperimentRow, error) {
	if lock {
		state, err := q.LockChatExperiment(ctx, id)
		return ReadChatExperimentRow(state), err
	}
	return q.ReadChatExperiment(ctx, id)
}
