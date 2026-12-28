//go:build integration

package resourcecreate_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"sciedu-backend/internal/auth"
	"sciedu-backend/internal/content"
	"sciedu-backend/internal/question"
	"sciedu-backend/internal/resourcecreate"

	middlewareutil "github.com/NYCU-SDC/summer/pkg/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type managementRoles struct{}

func (managementRoles) ActiveUserRoles(context.Context, uuid.UUID) ([]auth.Role, error) {
	return []auth.Role{auth.ADMIN}, nil
}

func TestResourceCreationReplayPostgres(t *testing.T) {
	dsn := os.Getenv("RESOURCE_CREATION_INTEGRATION_DATABASE_URL")
	if dsn == "" {
		t.Skip("set RESOURCE_CREATION_INTEGRATION_DATABASE_URL to a disposable database migrated through 27")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	defer pool.Close()

	actor := uuid.New()
	_, err = pool.Exec(ctx, "INSERT INTO users (id, email, name, roles) VALUES ($1, $2, 'replay test', ARRAY['ADMIN']::user_role[])", actor, actor.String()+"@example.test")
	require.NoError(t, err)

	runner := resourcecreate.NewRunner(pool)
	service := content.NewService(content.New(pool), nil)
	questionStore := question.NewStore(pool)
	questionService := question.NewQuestionService(questionStore, question.NewOptionService(questionStore, nil), nil)
	questionHandler := question.NewHandler(questionService, nil, nil, nil).WithQuestionCreation(runner)
	set := middlewareutil.NewSet(func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			next(w, r.WithContext(auth.ContextWithUserID(r.Context(), actor)))
		}
	})
	authorizer := auth.NewAuthorizer(managementRoles{}, nil)
	mux := http.NewServeMux()
	content.NewHandler(service, nil).WithTextCreation(service, runner).RegisterRoutes(mux, set, authorizer)
	questionHandler.RegisterRoutes(mux, set, authorizer)

	key := uuid.NewString()
	call := func(path, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	text := call("/api/content/text", `{"content":" hello "}`)
	require.Equal(t, http.StatusCreated, text.Code, text.Body.String())
	replayedText := call("/api/content/text", `{ "content" : " hello " }`)
	require.Equal(t, text.Code, replayedText.Code)
	require.Equal(t, text.Body.String(), replayedText.Body.String())
	_, err = pool.Exec(ctx, "UPDATE resource_creation_replays SET expires_at=now()-interval '1 hour' WHERE actor_id=$1 AND resource_path='/api/content/text'", actor)
	require.NoError(t, err)
	expired := call("/api/content/text", `{"content":" hello "}`)
	require.Equal(t, text.Code, expired.Code)
	require.Equal(t, text.Body.String(), expired.Body.String())
	require.Contains(t, text.Body.String(), `"content":" hello "`)
	conflictingText := call("/api/content/text", `{"content":"hello"}`)
	require.Equal(t, http.StatusConflict, conflictingText.Code)
	var textProblem struct{ Type string }
	require.NoError(t, json.Unmarshal(conflictingText.Body.Bytes(), &textProblem))
	require.Equal(t, "urn:sciedu:problem:IDEMPOTENCY_KEY_REUSED", textProblem.Type)
	var count int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM contents WHERE creator_id=$1 AND type='TEXT'", actor).Scan(&count))
	require.Equal(t, 1, count)

	var textResponse struct{ ID uuid.UUID }
	require.NoError(t, json.Unmarshal(text.Body.Bytes(), &textResponse))
	var creator uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "SELECT creator_id FROM contents WHERE id = $1", textResponse.ID).Scan(&creator))
	require.Equal(t, actor, creator)

	// Identical key, different endpoint. Object member order does not change
	// the question's semantic request, and replay retains the option UUID.
	first := call("/api/questions", `{"type":"CHOICE","content":"pick one","options":[{"label":"A","content":"first"}]}`)
	require.Equal(t, http.StatusCreated, first.Code, first.Body.String())
	var questionResponse struct {
		ID      uuid.UUID
		Options []struct{ ID uuid.UUID }
	}
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &questionResponse))
	require.NotEqual(t, uuid.Nil, questionResponse.ID)
	require.Len(t, questionResponse.Options, 1)
	require.NotEqual(t, uuid.Nil, questionResponse.Options[0].ID)

	_, err = pool.Exec(ctx, "UPDATE options SET content = 'edited' WHERE id = $1", questionResponse.Options[0].ID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "UPDATE resource_creation_replays SET expires_at=now()-interval '1 hour' WHERE actor_id=$1 AND resource_path='/api/questions'", actor)
	require.NoError(t, err)
	second := call("/api/questions", `{"options":[{"content":"first","label":"A"}],"content":"pick one","type":"CHOICE"}`)
	require.Equal(t, first.Code, second.Code)
	require.Equal(t, first.Body.String(), second.Body.String())

	conflict := call("/api/questions", `{"type":"TEXT","content":"different"}`)
	require.Equal(t, http.StatusConflict, conflict.Code)
	require.Contains(t, conflict.Body.String(), "urn:sciedu:problem:IDEMPOTENCY_KEY_REUSED")
}
