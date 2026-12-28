//go:build integration

package question

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"
)

func TestQuestionDeletionWaitsForSubmissionPostgres(t *testing.T) {
	store, pool := newQuestionIntegrationStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var student, questionID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO users(email,name,roles)
		VALUES ($1,'submission protection',ARRAY['STUDENT']::user_role[]) RETURNING id`, uuid.NewString()+"@example.test").Scan(&student))
	experiment := newAnswerTestExperiment(t, pool, student)
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO questions(type,content)
		VALUES ('TEXT','submission protection') RETURNING id`).Scan(&questionID))

	submission, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = submission.Rollback(ctx) }()
	var pid int
	require.NoError(t, submission.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	q := store.WithTx(submission)
	_, err = q.LockAnswerQuestion(ctx, questionID)
	require.NoError(t, err)
	answer, err := q.CreateAnswer(ctx, CreateAnswerParams{
		QuestionID: questionID, UserID: student, ExperimentID: experiment,
		TextAnswer: pgtype.Text{String: "preserve this answer", Valid: true},
	})
	require.NoError(t, err)

	service := NewQuestionService(store, NewOptionService(store, nil), nil)
	result := make(chan error, 1)
	go func() { result <- service.Delete(ctx, questionID) }()
	// Wait for PostgreSQL to confirm that deletion is blocked on the same
	// question lock, rather than depending on goroutine scheduling.
	require.Eventually(t, func() bool {
		var blocked bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid))
		)`, int32(pid)).Scan(&blocked)
		return err == nil && blocked
	}, 3*time.Second, 20*time.Millisecond)
	require.NoError(t, submission.Commit(ctx))
	select {
	case err := <-result:
		require.ErrorIs(t, err, errQuestionHasSubmissions)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	var text string
	require.NoError(t, pool.QueryRow(ctx, "SELECT text_answer FROM answers WHERE id = $1", answer.ID).Scan(&text))
	require.Equal(t, "preserve this answer", text)
	require.ErrorIs(t, service.Delete(ctx, questionID), errQuestionHasSubmissions)
	_, err = service.UpdateWithOptions(ctx, questionID, QuestionRequest{Type: "TEXT", Content: "changed"}, nil)
	require.ErrorIs(t, err, errQuestionHasSubmissions)
	stored, err := store.GetQuestion(ctx, questionID)
	require.NoError(t, err)
	require.Equal(t, "submission protection", stored.Content)
}

func TestUnreferencedQuestionDeletionPostgres(t *testing.T) {
	store, pool := newQuestionIntegrationStore(t)
	ctx := t.Context()
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "INSERT INTO questions(type,content) VALUES ('TEXT','unused') RETURNING id").Scan(&id))
	service := NewQuestionService(store, NewOptionService(store, nil), nil)
	require.NoError(t, service.Delete(ctx, id))
	_, err := store.GetQuestion(ctx, id)
	require.True(t, errors.Is(err, pgx.ErrNoRows))
}

func TestLegacyQuestionUpdateRevisesEveryEditableCoursePostgres(t *testing.T) {
	store, pool := newQuestionIntegrationStore(t)
	ctx := t.Context()
	var questionID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "INSERT INTO questions(type,content) VALUES ('TEXT','original') RETURNING id").Scan(&questionID))
	courses := []uuid.UUID{uuid.New(), uuid.New()}
	for _, course := range courses {
		page := uuid.New()
		_, err := pool.Exec(ctx, "INSERT INTO courses(id,code,title) VALUES ($1,$2,'editable')", course, course.String())
		require.NoError(t, err)
		_, err = pool.Exec(ctx, "INSERT INTO pages(id,course_id,title,display_order) VALUES ($1,$2,'page',0)", page, course)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, "INSERT INTO page_blocks(page_id,question_id,display_order,required) VALUES ($1,$2,0,false)", page, questionID)
		require.NoError(t, err)
	}
	checkRevisions := func(want int64) {
		t.Helper()
		for _, course := range courses {
			var revision int64
			require.NoError(t, pool.QueryRow(ctx, "SELECT revision FROM courses WHERE id=$1", course).Scan(&revision))
			require.Equal(t, want, revision)
		}
	}
	service := NewQuestionService(store, NewOptionService(store, nil), nil)
	checkRevisions(1)
	updated, err := service.UpdateWithOptions(ctx, questionID, QuestionRequest{Type: "TEXT", Content: "changed"}, nil)
	require.NoError(t, err)
	require.Equal(t, "changed", updated.Content)
	checkRevisions(2)
	_, err = pool.Exec(ctx, "UPDATE courses SET presentation='{}' WHERE id=$1", courses[1])
	require.NoError(t, err)
	_, err = service.UpdateWithOptions(ctx, questionID, QuestionRequest{Type: "TEXT", Content: "blocked v2"}, nil)
	require.ErrorIs(t, err, errQuestionUpdateReferenced)
	checkRevisions(2)
	_, err = pool.Exec(ctx, "UPDATE courses SET presentation=NULL WHERE id=$1", courses[1])
	require.NoError(t, err)
	for _, state := range []struct {
		schema int
		usage  string
	}{{2, "NEVER_USED"}, {1, "USED"}, {1, "UNKNOWN"}} {
		_, err := pool.Exec(ctx, "UPDATE course_resource_state SET schema_version=$2, usage_state=$3 WHERE course_id=$1", courses[1], state.schema, state.usage)
		require.NoError(t, err)
		_, err = service.UpdateWithOptions(ctx, questionID, QuestionRequest{Type: "TEXT", Content: "blocked"}, nil)
		require.ErrorIs(t, err, errQuestionUpdateReferenced)
		checkRevisions(2)
	}
	stored, err := store.GetQuestion(ctx, questionID)
	require.NoError(t, err)
	require.Equal(t, "changed", stored.Content)
}

func TestCourseProtectionSurvivesExperimentStatusRollbackPostgres(t *testing.T) {
	store, pool := newQuestionIntegrationStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	course := uuid.New()
	_, err := pool.Exec(ctx, "INSERT INTO courses(id,code,title) VALUES ($1,$2,'course')", course, course.String())
	require.NoError(t, err)
	var actor, experiment uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "INSERT INTO users(email,name,roles) VALUES ($1,'owner',ARRAY['ADMIN']::user_role[]) RETURNING id", uuid.NewString()+"@example.test").Scan(&actor))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO experiments
		(created_by,name,configuration,scheduled_start_at,scheduled_end_at)
		VALUES ($1,'activation protection','{"maxAttempts":1,"allowRetry":false,"showScore":true,"showExplanations":false,"gradingMode":"AUTOMATIC","correctAnswerReleaseMode":"NEVER"}',
		now()-interval '1 hour',now()+interval '1 hour') RETURNING id`, actor).Scan(&experiment))
	_, err = pool.Exec(ctx, "INSERT INTO experiment_courses(experiment_id,course_id) VALUES ($1,$2)", experiment, course)
	require.NoError(t, err)
	assertState := func(want string) {
		t.Helper()
		var state string
		require.NoError(t, pool.QueryRow(ctx, "SELECT usage_state FROM course_resource_state WHERE course_id=$1", course).Scan(&state))
		require.Equal(t, want, state)
	}
	assertState("NEVER_USED")
	var questionID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "INSERT INTO questions(type,content) VALUES ('TEXT','before activation') RETURNING id").Scan(&questionID))
	var page uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "INSERT INTO pages(course_id,title,display_order) VALUES ($1,'page',0) RETURNING id", course).Scan(&page))
	_, err = pool.Exec(ctx, "INSERT INTO page_blocks(page_id,question_id,display_order,required) VALUES ($1,$2,0,false)", page, questionID)
	require.NoError(t, err)
	activation, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = activation.Rollback(ctx) }()
	var pid int32
	require.NoError(t, activation.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	_, err = activation.Exec(ctx, "UPDATE experiments SET status='ACTIVE' WHERE id=$1", experiment)
	require.NoError(t, err)
	service := NewQuestionService(store, NewOptionService(store, nil), nil)
	result := make(chan error, 1)
	go func() {
		_, err := service.UpdateWithOptions(ctx, questionID, QuestionRequest{Type: "TEXT", Content: "after activation"}, nil)
		result <- err
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting)
		return err == nil && waiting
	}, 3*time.Second, 20*time.Millisecond)
	require.NoError(t, activation.Commit(ctx))
	select {
	case err := <-result:
		require.ErrorIs(t, err, errQuestionUpdateReferenced)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stored, err := store.GetQuestion(ctx, questionID)
	require.NoError(t, err)
	require.Equal(t, "before activation", stored.Content)
	var revision int64
	require.NoError(t, pool.QueryRow(ctx, "SELECT revision FROM courses WHERE id=$1", course).Scan(&revision))
	require.EqualValues(t, 1, revision)
	assertState("USED")
	_, err = pool.Exec(ctx, "UPDATE experiments SET status='DRAFT' WHERE id=$1", experiment)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "DELETE FROM experiment_courses WHERE experiment_id=$1", experiment)
	require.NoError(t, err)
	assertState("USED")
	late := uuid.New()
	_, err = pool.Exec(ctx, "INSERT INTO courses(id,code,title) VALUES ($1,$2,'late course')", late, late.String())
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "INSERT INTO experiment_courses(experiment_id,course_id) VALUES ($1,$2)", experiment, late)
	require.NoError(t, err)
	var state string
	require.NoError(t, pool.QueryRow(ctx, "SELECT usage_state FROM course_resource_state WHERE course_id=$1", late).Scan(&state))
	require.Equal(t, "USED", state)
}
