//go:build integration

package resourcecreate_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sciedu-backend/internal/auth"
	"sciedu-backend/internal/content"
	"sciedu-backend/internal/course"
	"sciedu-backend/internal/experiment"
	"sciedu-backend/internal/page"
	"sciedu-backend/internal/question"

	middlewareutil "github.com/NYCU-SDC/summer/pkg/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestLegacyOwnerlessResourceReusePostgres(t *testing.T) {
	dsn := os.Getenv("RESOURCE_VISIBILITY_INTEGRATION_DATABASE_URL")
	if dsn == "" {
		t.Skip("use a disposable database migrated through 30")
	}
	ctx := t.Context()
	db, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	defer db.Close()
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := db.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	admin, manager, student, departed := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	roles := resourceRoles{admin: auth.ADMIN, manager: auth.EXPERIMENTER, student: auth.STUDENT}
	for _, id := range []uuid.UUID{admin, departed} {
		exec("INSERT INTO users(id,email,name,roles) VALUES ($1,$2,'creator',ARRAY['ADMIN']::user_role[])", id, id.String()+"@example.test")
	}
	textID, mediaID, stagedID, departedID, retiredID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	path := filepath.Join(t.TempDir(), "legacy.bin")
	require.NoError(t, os.WriteFile(path, []byte("legacy bytes"), 0o600))
	// The upgrade verification seeds these rows before migration 27. This
	// fixture sets the same marker to test the post-upgrade APIs in isolation.
	exec("INSERT INTO contents(id,type,content,legacy_shared) VALUES ($1,'TEXT','legacy text',true),($2,'MEDIA',$3,true),($4,'MEDIA',$3,true)", textID, mediaID, path, retiredID)
	exec("INSERT INTO contents(id,type,content,creator_id) VALUES ($1,'TEXT','private',$2),($3,'TEXT','departed',$4)", stagedID, admin, departedID, departed)
	exec("DELETE FROM users WHERE id=$1", departed)
	exec("INSERT INTO media_resource_lifecycle VALUES ($1,now(),now())", retiredID)
	courseID, pageID := uuid.New(), uuid.New()
	exec("INSERT INTO courses(id,code,title) VALUES ($1,$2,'reuse')", courseID, courseID.String())
	exec("INSERT INTO pages(id,course_id,title,display_order) VALUES ($1,$2,'reuse',0)", pageID, courseID)

	q := content.New(db)
	cs := content.NewService(q, nil)
	experiments := experiment.NewStore(db)
	reads := content.NewVisibleResources(q, auth.ResourceVisibility{
		Roles: roles,
		CurrentExperiment: func(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
			current, err := experiments.ListCurrentForStudent(ctx, id)
			if err != nil || len(current) != 1 {
				return uuid.Nil, err
			}
			return current[0].ID, nil
		},
	}, nil)
	authorizer := auth.NewAuthorizer(roles, nil)
	mux := http.NewServeMux()
	set := middlewareutil.NewSet()
	content.NewHandler(cs, nil).WithVisibility(reads).RegisterRoutes(mux, set, authorizer)
	pages := page.NewStore(db)
	courses := course.NewStore(db)
	blocks := page.NewBlockService(pages, pages, cs, nil, nil).WithContentReferenceAccess(reads.CheckReference)
	page.NewHandler(page.NewPageService(pages, blocks, course.NewService(courses, roles, courses, nil), nil), blocks, nil).
		RegisterRoutes(mux, set, authorizer)
	call := func(actor uuid.UUID, method, url, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(auth.ContextWithUserID(req.Context(), actor))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}
	textURL := "/api/content/text/"
	mediaURL := "/api/content/media/"
	for _, id := range []uuid.UUID{stagedID, departedID} {
		require.Equal(t, http.StatusNotFound, call(manager, http.MethodGet, textURL+id.String(), "").Code)
	}
	require.Equal(t, http.StatusOK, call(admin, http.MethodGet, textURL+stagedID.String(), "").Code)
	require.Equal(t, http.StatusNotFound, call(student, http.MethodGet, textURL+textID.String(), "").Code)
	require.Equal(t, http.StatusNotFound, call(student, http.MethodGet, mediaURL+mediaID.String(), "").Code)
	require.Equal(t, http.StatusNotFound, call(manager, http.MethodGet, mediaURL+retiredID.String(), "").Code)
	require.Equal(t, http.StatusOK, call(manager, http.MethodGet, textURL+textID.String(), "").Code)
	download := call(manager, http.MethodGet, mediaURL+mediaID.String(), "")
	require.Equal(t, http.StatusOK, download.Code, download.Body.String())
	require.Equal(t, "legacy bytes", download.Body.String())
	batch := call(manager, http.MethodPost, textURL+"batch", fmt.Sprintf(`{"ids":["%s","%s","%s"]}`, textID, stagedID, departedID))
	require.Equal(t, http.StatusOK, batch.Code, batch.Body.String())
	require.JSONEq(t, fmt.Sprintf(`[{"id":"%s","content":"legacy text","type":"TEXT"}]`, textID), batch.Body.String())
	list := call(manager, http.MethodGet, "/api/content/text?pageSize=100", "")
	require.Equal(t, http.StatusOK, list.Code, list.Body.String())
	var result struct {
		Items      []struct{ ID uuid.UUID }
		TotalItems int
	}
	require.NoError(t, json.Unmarshal(list.Body.Bytes(), &result))
	require.Equal(t, len(result.Items), result.TotalItems)
	require.Contains(t, list.Body.String(), textID.String())
	require.NotContains(t, list.Body.String(), stagedID.String())
	require.NotContains(t, list.Body.String(), departedID.String())

	blocksURL := "/api/pages/" + pageID.String() + "/blocks"
	payload := func(kind string, id uuid.UUID) string {
		return fmt.Sprintf(`{"type":"%s","resourceId":"%s","displayOrder":0,"required":false}`, kind, id)
	}
	require.Equal(t, http.StatusForbidden, call(student, http.MethodPost, blocksURL, payload("TEXT", textID)).Code)
	for _, id := range []uuid.UUID{stagedID, departedID} {
		require.Equal(t, http.StatusBadRequest, call(manager, http.MethodPost, blocksURL, payload("TEXT", id)).Code)
	}
	require.Equal(t, http.StatusBadRequest, call(manager, http.MethodPost, blocksURL, payload("MEDIA", retiredID)).Code)
	created := call(manager, http.MethodPost, blocksURL, payload("TEXT", textID))
	require.Equal(t, http.StatusCreated, created.Code, created.Body.String())
	var block struct{ ID uuid.UUID }
	require.NoError(t, json.Unmarshal(created.Body.Bytes(), &block))
	blockURL := blocksURL + "/" + block.ID.String()
	updated := call(manager, http.MethodPut, blockURL, payload("MEDIA", mediaID))
	require.Equal(t, http.StatusOK, updated.Code, updated.Body.String())
	require.Equal(t, http.StatusNoContent, call(manager, http.MethodDelete, blockURL, "").Code)
	require.Equal(t, http.StatusOK, call(manager, http.MethodGet, mediaURL+mediaID.String(), "").Code)
	reused := call(manager, http.MethodPost, blocksURL, payload("MEDIA", mediaID))
	require.Equal(t, http.StatusCreated, reused.Code, reused.Body.String())
}

type resourceRoles map[uuid.UUID]auth.Role

func (roles resourceRoles) ActiveUserRoles(_ context.Context, id uuid.UUID) ([]auth.Role, error) {
	if role, ok := roles[id]; ok {
		return []auth.Role{role}, nil
	}
	return nil, nil
}

func TestResourceVisibilityPostgres(t *testing.T) {
	dsn := os.Getenv("RESOURCE_VISIBILITY_INTEGRATION_DATABASE_URL")
	if dsn == "" {
		t.Skip("set RESOURCE_VISIBILITY_INTEGRATION_DATABASE_URL to a disposable database migrated through material images")
	}
	ctx := t.Context()
	db, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	defer db.Close()
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := db.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	admin, outsider, student := uuid.New(), uuid.New(), uuid.New()
	for id, role := range (resourceRoles{admin: auth.ADMIN, outsider: auth.EXPERIMENTER, student: auth.STUDENT}) {
		exec("INSERT INTO users (id, email, name, roles) VALUES ($1, $2, 'visibility test', ARRAY[$3::user_role])", id, id.String()+"@example.test", string(role))
	}
	experimentID, otherExperiment := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{experimentID, otherExperiment} {
		exec(`INSERT INTO experiments (id, created_by, name, configuration, status, scheduled_start_at, scheduled_end_at)
		      VALUES ($1, $2, 'visibility test', $3::jsonb, 'ACTIVE', now() - interval '1 hour', now() + interval '1 hour')`,
			id, admin, `{"maxAttempts":1,"allowRetry":false,"showScore":false,"showExplanations":false,"gradingMode":"MANUAL","correctAnswerReleaseMode":"NEVER"}`)
	}
	exec("INSERT INTO experiment_participants (experiment_id, user_id) VALUES ($1, $2)", experimentID, student)

	addPage := func(expID uuid.UUID, status string) uuid.UUID {
		courseID, pageID := uuid.New(), uuid.New()
		exec("INSERT INTO courses (id, code, title, status) VALUES ($1, $2, 'visibility test', $3)", courseID, courseID.String(), status)
		exec("INSERT INTO experiment_courses (experiment_id, course_id) VALUES ($1, $2)", expID, courseID)
		exec("INSERT INTO pages (id, course_id, title, display_order) VALUES ($1, $2, 'test', 0)", pageID, courseID)
		return pageID
	}
	visiblePage := addPage(experimentID, "PUBLISHED")
	hiddenPage := addPage(otherExperiment, "PUBLISHED")
	draftPage := addPage(experimentID, "DRAFT")
	addText := func(pageID uuid.UUID) uuid.UUID {
		id := uuid.New()
		exec("INSERT INTO contents (id, type, content, creator_id) VALUES ($1, 'TEXT', 'test', $2)", id, admin)
		if pageID != uuid.Nil {
			exec("INSERT INTO page_blocks (page_id, content_id, display_order, required) VALUES ($1, $2, 0, false)", pageID, id)
		}
		return id
	}
	shown, hidden, draft, staged := addText(visiblePage), addText(hiddenPage), addText(draftPage), addText(uuid.Nil)
	shownQ, hiddenQ := uuid.New(), uuid.New()
	for page, id := range map[uuid.UUID]uuid.UUID{visiblePage: shownQ, hiddenPage: hiddenQ} {
		exec("INSERT INTO questions (id, type, content) VALUES ($1, 'TEXT', 'test')", id)
		exec("INSERT INTO page_blocks (page_id, question_id, display_order, required) VALUES ($1, $2, 1, false)", page, id)
	}
	optionID, answerID := uuid.New(), uuid.New()
	exec("UPDATE questions SET type = 'CHOICE' WHERE id = $1", shownQ)
	exec("INSERT INTO options (id, question_id, label, content) VALUES ($1, $2, 'A', 'visible option')", optionID, shownQ)
	exec("INSERT INTO correct_answers (question_id, type, selected_option_id) VALUES ($1, 'CHOICE', $2)", shownQ, optionID)
	exec("INSERT INTO answers (id, question_id, user_id, experiment_id, selected_option_id) VALUES ($1, $2, $3, $4, $5)", answerID, shownQ, student, experimentID, optionID)
	exec("INSERT INTO answer_results (answer_id, status) VALUES ($1, 'PENDING')", answerID)
	hiddenMedia := uuid.New()
	exec("INSERT INTO contents (id, type, content, creator_id) VALUES ($1, 'MEDIA', 'must-not-open', $2)", hiddenMedia, admin)
	exec("INSERT INTO page_blocks (page_id, content_id, display_order, required) VALUES ($1, $2, 2, false)", hiddenPage, hiddenMedia)

	roles := resourceRoles{admin: auth.ADMIN, outsider: auth.EXPERIMENTER, student: auth.STUDENT}
	exp := experiment.NewStore(db)
	access := auth.ResourceVisibility{
		Roles: roles,
		CurrentExperiment: func(ctx context.Context, studentID uuid.UUID) (uuid.UUID, error) {
			current, err := exp.ListCurrentForStudent(ctx, studentID)
			if err != nil || len(current) != 1 {
				return uuid.Nil, err
			}
			return current[0].ID, nil
		},
	}
	q := content.New(db)
	cs := content.NewService(q, nil)
	qs := question.NewStore(db)
	questions := question.NewQuestionService(qs, question.NewOptionService(qs, nil), nil)
	mux := http.NewServeMux()
	authorizer := auth.NewAuthorizer(roles, nil)
	set := middlewareutil.NewSet()
	content.NewHandler(cs, nil).WithVisibility(content.NewVisibleResources(q, access, nil)).RegisterRoutes(mux, set, authorizer)
	question.NewHandler(questions, nil, nil, nil).WithVisibility(qs.Queries, access).RegisterRoutes(mux, set, authorizer)

	call := func(actor uuid.UUID, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if actor != uuid.Nil {
			req = req.WithContext(auth.ContextWithUserID(req.Context(), actor))
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	get := func(actor uuid.UUID, path string) *httptest.ResponseRecorder {
		return call(actor, http.MethodGet, path, "")
	}
	require.Equal(t, http.StatusUnauthorized, get(uuid.Nil, "/api/content/text").Code)
	require.Equal(t, http.StatusOK, get(student, "/api/content/text/"+shown.String()).Code)
	for _, id := range []uuid.UUID{hidden, draft, staged} {
		require.Equal(t, http.StatusNotFound, get(student, "/api/content/text/"+id.String()).Code)
	}
	for _, id := range []uuid.UUID{hidden, uuid.New()} {
		miss := call(student, http.MethodPost, "/api/content/text/batch", fmt.Sprintf(`{"ids":["%s"]}`, id))
		require.Equal(t, http.StatusNotFound, miss.Code, miss.Body.String())
		require.Equal(t, "application/problem+json", miss.Header().Get("Content-Type"))
		require.NotContains(t, miss.Body.String(), id.String())
	}
	require.Equal(t, http.StatusOK, get(admin, "/api/content/text/"+staged.String()).Code)
	require.Equal(t, http.StatusNotFound, get(outsider, "/api/content/text/"+staged.String()).Code)
	require.Equal(t, http.StatusOK, get(outsider, "/api/content/text/"+hidden.String()).Code)
	rec := get(student, "/api/content/text")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var list struct {
		Items      []struct{ ID uuid.UUID }
		TotalItems int
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Equal(t, 1, list.TotalItems)
	require.Len(t, list.Items, 1)
	require.Equal(t, shown, list.Items[0].ID)
	batch, err := json.Marshal(map[string][]uuid.UUID{"ids": {shown, hidden, draft, staged}})
	require.NoError(t, err)
	rec = call(student, http.MethodPost, "/api/content/text/batch", string(batch))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `[{"id":"`+shown.String()+`","type":"TEXT","content":"test"}]`, rec.Body.String())
	choice := `{"id":"` + shownQ.String() + `","type":"CHOICE","content":"test","options":[{"id":"` + optionID.String() + `","label":"A","content":"visible option"}]}`
	rec = get(student, "/api/questions/"+shownQ.String())
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, choice, rec.Body.String())
	require.Equal(t, http.StatusNotFound, get(student, "/api/questions/"+hiddenQ.String()).Code)
	rec = get(student, "/api/questions")
	require.Equal(t, http.StatusOK, rec.Code)
	require.JSONEq(t, "["+choice+"]", rec.Body.String())
	require.Equal(t, http.StatusNotFound, get(student, "/api/content/media/"+hiddenMedia.String()).Code)

	contextOnly, foreignContext := addText(uuid.Nil), addText(uuid.Nil)
	require.Equal(t, http.StatusNotFound, get(student, "/api/content/text/"+contextOnly.String()).Code)
	for page, text := range map[uuid.UUID]uuid.UUID{visiblePage: contextOnly, hiddenPage: foreignContext} {
		exec("UPDATE pages SET presentation = jsonb_build_object('contextTextIds',jsonb_build_array($1::uuid)) WHERE id=$2", text, page)
	}
	require.Equal(t, http.StatusOK, get(student, "/api/content/text/"+contextOnly.String()).Code)
	require.Equal(t, http.StatusNotFound, get(student, "/api/content/text/"+foreignContext.String()).Code)
	require.Equal(t, http.StatusOK, get(outsider, "/api/content/text/"+contextOnly.String()).Code)
	rec = get(student, "/api/content/text?page=2&pageSize=1")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Equal(t, 2, list.TotalItems)
	require.Len(t, list.Items, 1)
	require.Contains(t, []uuid.UUID{shown, contextOnly}, list.Items[0].ID)
	rec = call(student, http.MethodPost, "/api/content/text/batch", fmt.Sprintf(`{"ids":["%s","%s"]}`, contextOnly, foreignContext))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, fmt.Sprintf(`[{"id":"%s","type":"TEXT","content":"test"}]`, contextOnly), rec.Body.String())
}
