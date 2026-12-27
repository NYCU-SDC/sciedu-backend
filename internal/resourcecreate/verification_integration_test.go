//go:build integration

package resourcecreate_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"sciedu-backend/internal/auth"
	"sciedu-backend/internal/content"
	"sciedu-backend/internal/question"
	"sciedu-backend/internal/resourcecreate"

	middlewareutil "github.com/NYCU-SDC/summer/pkg/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func newReplayVerification(t *testing.T) (*pgxpool.Pool, uuid.UUID, *http.ServeMux) {
	t.Helper()
	dsn := os.Getenv("RESOURCE_CREATION_INTEGRATION_DATABASE_URL")
	if dsn == "" {
		t.Skip("set RESOURCE_CREATION_INTEGRATION_DATABASE_URL to the disposable SCIEDU-147 fresh database")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	db := cfg.ConnConfig.Database
	require.Equal(t, "127.0.0.1", cfg.ConnConfig.Host)
	require.True(t, strings.HasPrefix(db, "sciedu147_") && strings.HasSuffix(db, "_fresh"),
		"failure-injection tests require the dedicated disposable fresh database")
	require.GreaterOrEqual(t, cfg.MaxConns, int32(3))
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, pool.Ping(t.Context()))
	actor := uuid.New()
	_, err = pool.Exec(t.Context(), "INSERT INTO users (id,email,name,roles) VALUES ($1,$2,'replay verification',ARRAY['ADMIN']::user_role[])", actor, actor.String()+"@example.test")
	require.NoError(t, err)

	runner := resourcecreate.NewRunner(pool)
	texts := content.NewService(content.New(pool), nil)
	qs := question.NewStore(pool)
	questions := question.NewQuestionService(qs, question.NewOptionService(qs, nil), nil)
	set := middlewareutil.NewSet(func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			next(w, r.WithContext(auth.ContextWithUserID(r.Context(), actor)))
		}
	})
	mux := http.NewServeMux()
	authorizer := auth.NewAuthorizer(managementRoles{}, nil)
	content.NewHandler(texts, nil).WithTextCreation(texts, runner).RegisterRoutes(mux, set, authorizer)
	question.NewHandler(questions, nil, nil, nil).WithQuestionCreation(runner).RegisterRoutes(mux, set, authorizer)
	return pool, actor, mux
}

func postReplayVerification(ctx context.Context, mux *http.ServeMux, path, key, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", key)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r)
	return rec
}

func installReplayTrigger(t *testing.T, pool *pgxpool.Pool, actor uuid.UUID, table, body string) func() {
	t.Helper()
	name := "verify147_" + strings.ReplaceAll(actor.String(), "-", "")
	_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $body$ BEGIN %s RETURN NEW; END; $body$", name, body))
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := pool.Exec(ctx, "DROP FUNCTION "+name+"() CASCADE")
		if err != nil {
			t.Errorf("remove test-only trigger function: %v", err)
		}
	})
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TRIGGER %s BEFORE INSERT ON %s FOR EACH ROW EXECUTE FUNCTION %s()", name, table, name))
	require.NoError(t, err)
	return func() {
		t.Helper()
		_, err := pool.Exec(t.Context(), fmt.Sprintf("DROP TRIGGER %s ON %s", name, table))
		require.NoError(t, err)
	}
}

func requireReplayRow(t *testing.T, pool *pgxpool.Pool, actor uuid.UUID, key, path string, response *httptest.ResponseRecorder) {
	t.Helper()
	var status int
	var body []byte
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT response_status, response_body FROM resource_creation_replays
		WHERE actor_id = $1 AND method = 'POST' AND resource_path = $2 AND idempotency_key = $3`,
		actor, path, uuid.MustParse(key)).Scan(&status, &body))
	require.Equal(t, response.Code, status)
	require.Equal(t, response.Body.Bytes(), body)
}

func TestConcurrentResourceCreationPostgres(t *testing.T) {
	pool, actor, mux := newReplayVerification(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	gate, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = gate.Rollback(context.Background()) }()
	var pid int32
	require.NoError(t, gate.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	// Two-key advisory locks are separate from the runner's one-key lock.
	_, err = gate.Exec(ctx, "SELECT pg_advisory_xact_lock(147, $1::int)", pid)
	require.NoError(t, err)
	installReplayTrigger(t, pool, actor, "contents", fmt.Sprintf(
		"IF NEW.creator_id = '%s'::uuid THEN PERFORM pg_advisory_xact_lock(147, %d); END IF;", actor, pid))

	const path = "/api/content/text"
	key := uuid.NewString()
	data := `{"content":"concurrent verification"}`
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- postReplayVerification(ctx, mux, path, key, data) }()
	require.Eventually(t, func() bool {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
			AND query LIKE '%INSERT INTO contents%' AND $1::int = ANY(pg_blocking_pids(pid))
		)`, pid).Scan(&waiting)
		return err == nil && waiting
	}, 5*time.Second, 20*time.Millisecond, "first request must be inside its insert while holding the idempotency lock")

	concurrent := postReplayVerification(ctx, mux, path, key, data)
	require.Equal(t, http.StatusConflict, concurrent.Code, concurrent.Body.String())
	require.Contains(t, concurrent.Body.String(), "urn:sciedu:problem:REQUEST_IN_PROGRESS")
	require.NoError(t, gate.Commit(ctx))
	var committed *httptest.ResponseRecorder
	select {
	case committed = <-first:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.Equal(t, http.StatusCreated, committed.Code, committed.Body.String())
	replay := postReplayVerification(ctx, mux, path, key, data)
	require.Equal(t, committed.Code, replay.Code)
	require.Equal(t, committed.Body.String(), replay.Body.String())
	requireReplayRow(t, pool, actor, key, path, committed)

	var resources, records int
	require.NoError(t, pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM contents WHERE creator_id = $1),
		(SELECT count(*) FROM resource_creation_replays WHERE actor_id = $1)`, actor).Scan(&resources, &records))
	require.Equal(t, 1, resources)
	require.Equal(t, 1, records)
}

func TestReplayWriteFailureRollsBackQuestionPostgres(t *testing.T) {
	pool, actor, mux := newReplayVerification(t)
	ctx := t.Context()
	const path = "/api/questions"
	key := uuid.NewString()
	prompt, option := "atomic prompt "+key, "atomic option "+key
	data := fmt.Sprintf(`{"type":"CHOICE","content":%q,"options":[{"label":"A","content":%q}]}`, prompt, option)
	witness := "verify147_witness_" + strings.ReplaceAll(actor.String(), "-", "")
	_, err := pool.Exec(ctx, "CREATE SEQUENCE "+witness)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), "DROP SEQUENCE "+witness)
		if err != nil {
			t.Errorf("remove test-only sequence: %v", err)
		}
	})
	removeFailure := installReplayTrigger(t, pool, actor, "resource_creation_replays", fmt.Sprintf(`
		IF NEW.actor_id = '%s'::uuid THEN
			IF NOT EXISTS (SELECT 1 FROM questions q JOIN options o ON o.question_id = q.id
			                WHERE q.content = '%s' AND o.content = '%s') THEN
				RAISE EXCEPTION 'verification reached replay insert before domain inserts';
			END IF;
			PERFORM nextval('%s');
			RAISE EXCEPTION 'verification forced replay insert failure';
		END IF;
	`, actor, prompt, option, witness))
	assertCounts := func(want int) {
		t.Helper()
		var questions, options, replays int
		require.NoError(t, pool.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM questions WHERE content = $1),
			(SELECT count(*) FROM options WHERE content = $2),
			(SELECT count(*) FROM resource_creation_replays WHERE actor_id = $3)`,
			prompt, option, actor).Scan(&questions, &options, &replays))
		require.Equal(t, want, questions)
		require.Equal(t, want, options)
		require.Equal(t, want, replays)
	}
	failed := postReplayVerification(ctx, mux, path, key, data)
	require.Equal(t, http.StatusInternalServerError, failed.Code, failed.Body.String())
	// Sequences are nontransactional, so the marker proves the trigger fired
	// after both domain inserts even though the transaction rolled back.
	var reachedReplayInsert bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT is_called FROM "+witness).Scan(&reachedReplayInsert))
	require.True(t, reachedReplayInsert)
	assertCounts(0)
	removeFailure()
	retried := postReplayVerification(ctx, mux, path, key, data)
	require.Equal(t, http.StatusCreated, retried.Code, retried.Body.String())
	assertCounts(1)
	requireReplayRow(t, pool, actor, key, path, retried)
	replay := postReplayVerification(ctx, mux, path, key, data)
	require.Equal(t, retried.Code, replay.Code)
	require.Equal(t, retried.Body.String(), replay.Body.String())
	assertCounts(1)
}
