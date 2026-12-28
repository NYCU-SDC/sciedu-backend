//go:build integration

package experiment

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sciedu-backend/internal/auth"
	"sciedu-backend/internal/chat"
	"sciedu-backend/internal/content"
	courses "sciedu-backend/internal/course"
	"sciedu-backend/internal/materials"
	pages "sciedu-backend/internal/page"
	"sciedu-backend/internal/resourcecreate"
	"sync/atomic"

	middlewareutil "github.com/NYCU-SDC/summer/pkg/middleware"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestCourseChatLifecycle(t *testing.T) {
	db := newExperimentIntegrationPool(t)
	teacher := seedExperimentAPIActor(t, db)
	student := seedParticipantCandidate(t, db, []string{"STUDENT"}, nil)
	exp := seedExperimentForUpdate(t, db, teacher, StatusScheduled, "course chat", time.Now().Add(-time.Hour), time.Now().Add(time.Hour), Configuration{MaxAttempts: 1, GradingMode: GradingModeManual, CorrectAnswerReleaseMode: CorrectAnswerReleaseNever})
	original := seedAssignmentCourse(t, db, CourseStatusPUBLISHED)
	var removed, unavailable atomic.Bool
	page := uuid.New()
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := db.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	exec("INSERT INTO experiment_courses(experiment_id,course_id) VALUES ($1,$2)", exp, original)
	exec("INSERT INTO experiment_participants(experiment_id,user_id) VALUES ($1,$2)", exp, student)
	accepted := make(chan string, 1)
	finish := make(chan struct{})
	stop := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/presets":
			if unavailable.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if removed.Load() {
				_, _ = fmt.Fprint(w, "[]")
				return
			}
			_, _ = fmt.Fprint(w, `[{"name":"course-preset","description":"test"}]`)
		case "/agents":
			var req chat.AgentsRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			accepted <- req.Preset
			select {
			case <-finish:
			case <-stop:
				return
			}
			w.WriteHeader(400)
			_, _ = fmt.Fprint(w, `{"code":"PRESET_NOT_FOUND"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	defer close(stop)
	logger := zap.NewNop()
	roles := auth.NewStore(db)
	az := auth.NewAuthorizer(roles, logger)
	provider := chat.NewProvider(upstream.URL, upstream.Client(), nil)
	mux := http.NewServeMux()
	set := middlewareutil.NewSet()
	experiments := NewStore(db)
	NewHandler(NewServiceWithRoles(experiments, roles, logger).WithPresetCatalog(provider.PresetIDs), logger).RegisterRoutes(mux, set, az)
	chat.NewHandler(chat.NewService(db, provider, chat.New(db), chat.NewStreamHub(), logger), logger).RegisterRoutes(mux, set, az)
	editor := materials.NewService(materials.NewStore(db), logger).WithPresetCatalog(provider.PresetIDs)
	materials.NewHandler(editor, logger).RegisterRoutes(mux, set, az)
	store := courses.NewStore(db)
	svc := courses.NewService(store, roles, store, logger)
	courses.NewHandler(svc, editor, logger).WithCreation(resourcecreate.NewRunner(db)).WithPresetCatalog(provider.PresetIDs).RegisterRoutes(mux, set, az)
	cq := content.New(db)
	resources := content.NewService(cq, logger).WithResourceLifecycle(content.NewResourceLifecycle(db, cq, content.DocumentReferences{}))
	access := auth.ResourceVisibility{Roles: roles, CurrentExperiment: func(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
		current, err := experiments.ListCurrentForStudent(ctx, id)
		if err != nil || len(current) != 1 {
			return uuid.Nil, err
		}
		return current[0].ID, nil
	}}
	visible := content.NewVisibleResources(cq, access, logger)
	content.NewHandler(resources, logger).WithTextCreation(resources, resourcecreate.NewRunner(db)).WithVisibility(visible).RegisterRoutes(mux, set, az)
	ps := pages.NewStore(db)
	bs := pages.NewBlockService(ps, ps, resources, nil, logger).WithContentReferenceAccess(visible.CheckReference)
	pages.NewHandler(pages.NewPageService(ps, bs, svc, logger), bs, logger).RegisterRoutes(mux, set, az)
	key := uuid.NewString()
	call := func(actor uuid.UUID, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.ContextWithUserID(req.Context(), actor))
		req.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}
	expect := func(actor uuid.UUID, method, path, body string, status int) string {
		t.Helper()
		w := call(actor, method, path, body)
		require.Equal(t, status, w.Code, w.Body.String())
		return w.Body.String()
	}
	code := "integration-" + uuid.NewString()
	create := fmt.Sprintf(`{"code":%q,"title":"lesson"}`, code)
	created := expect(teacher, "POST", "/api/courses", create, 201)
	require.JSONEq(t, created, expect(teacher, "POST", "/api/courses", create, 201))
	require.Contains(t, expect(teacher, "POST", "/api/courses", strings.Replace(create, "lesson", "other", 1), 409), "IDEMPOTENCY_KEY_REUSED")
	var draft struct {
		ID       uuid.UUID
		Revision int64
	}
	require.NoError(t, json.Unmarshal([]byte(created), &draft))
	require.EqualValues(t, 1, draft.Revision)
	course := draft.ID
	pathCourse := "/api/courses/" + course.String()
	createText := func(value string) uuid.UUID {
		key = uuid.NewString()
		body := fmt.Sprintf(`{"content":%q}`, value)
		created := expect(teacher, "POST", "/api/content/text", body, 201)
		require.JSONEq(t, created, expect(teacher, "POST", "/api/content/text", body, 201))
		var text struct{ ID uuid.UUID }
		require.NoError(t, json.Unmarshal([]byte(created), &text))
		return text.ID
	}
	textID, hiddenID, block := createText("reading"), createText("context only"), uuid.New()
	hiddenPath := "/api/content/text/" + hiddenID.String()
	defer exec("DELETE FROM contents WHERE id IN ($1,$2)", textID, hiddenID)
	defer exec("DELETE FROM resource_creation_replays WHERE actor_id=$1", teacher)
	defer exec("DELETE FROM courses WHERE code IN ($1,$2)", code, code+"-copy")
	defer exec("DELETE FROM pages WHERE course_id IN (SELECT id FROM courses WHERE code IN ($1,$2))", code, code+"-copy")
	defer exec("DELETE FROM experiment_courses WHERE experiment_id=$1", exp)
	save := fmt.Sprintf(`{"expectedRevision":1,"document":{"schemaVersion":2,"code":%q,"title":"lesson","presetId":"course-preset",
 "presentation":{"version":2,"profile":"general","navigation":"stepper","chatAppearance":null},
 "pages":[{"id":%q,"title":"chat","blocks":[{"id":%q,"type":"TEXT","resourceId":%q,"required":false}],
 "presentation":{"version":2,"layout":{"reading":"stacked","questions":"column"},"stage":null,"mentalSet":null,"notice":null,"chatEnabled":true,"chatOverride":null,"contextTextIds":[%q],"nodes":[{"kind":"reading-group","id":%q,"children":[{"kind":"text","id":%q,"blockId":%q,"format":"markdown"}]}]}}]}}`, code, page, block, textID, hiddenID, uuid.New(), uuid.New(), block)
	expect(teacher, "PUT", pathCourse+"/editor", strings.Replace(save, `"schemaVersion"`, `"editable":true,"schemaVersion"`, 1), 400)
	expect(teacher, "PUT", pathCourse+"/editor", strings.Replace(save, "course-preset", "missing", 1), 422)
	unavailable.Store(true)
	require.Contains(t, expect(teacher, "PUT", pathCourse+"/editor", save, 503), "PRESET_CATALOG_UNAVAILABLE")
	unavailable.Store(false)
	saved := expect(teacher, "PUT", pathCourse+"/editor", save, 200)
	require.Contains(t, saved, "AVAILABLE")
	expect(student, "PUT", pathCourse+"/editor", save, 403)
	removed.Store(true)
	publish := `{"expectedRevision":2,"status":"PUBLISHED"}`
	published := expect(teacher, "PUT", pathCourse+"/status", publish, 200)
	require.Contains(t, published, "PRESET_REMOVED")
	require.Contains(t, published, `"availability":"REMOVED"`)
	removed.Store(false)
	require.JSONEq(t, published, expect(teacher, "PUT", pathCourse+"/status", publish, 200))
	expPath := "/api/experiments/" + exp.String()
	repl := expPath + "/courses/" + original.String() + "/replacement"
	target := fmt.Sprintf(`{"replacementCourseId":%q}`, course)
	expect(student, "GET", "/api/chat/presets", "", 403)
	require.Contains(t, expect(teacher, "GET", "/api/chat/presets", "", 200), "course-preset")
	added := expect(teacher, "POST", expPath+"/courses", fmt.Sprintf(`{"courseIds":[%q]}`, course), 200)
	require.Contains(t, added, "AVAILABLE")
	require.Contains(t, added, `"revision":3`)
	expect(student, "GET", hiddenPath, "", 404)
	require.Contains(t, expect(teacher, "PUT", repl, target, 409), "ASSIGNMENT_CONFLICT")
	var count int
	require.NoError(t, db.QueryRow(t.Context(), "SELECT count(*) FROM experiment_courses WHERE experiment_id=$1", exp).Scan(&count))
	require.Equal(t, 2, count)
	exec("DELETE FROM experiment_courses WHERE experiment_id=$1 AND course_id=$2", exp, course)
	first := expect(teacher, "PUT", repl, target, 200)
	require.Contains(t, first, "AVAILABLE")
	require.Contains(t, first, `"revision":3`)
	removed.Store(true)
	expect(teacher, "PUT", expPath+"/status", `{"status":"ACTIVE"}`, 200)
	var frozen bool
	require.NoError(t, db.QueryRow(t.Context(), `SELECT e.activation_history_state='ACTIVATED' AND e.first_activated_at IS NOT NULL AND c.usage_state='USED' AND c.first_used_at=e.first_activated_at FROM experiments e JOIN experiment_courses ec ON ec.experiment_id=e.id JOIN courses c ON c.id=ec.course_id WHERE e.id=$1`, exp).Scan(&frozen))
	require.True(t, frozen)
	require.Contains(t, expect(student, "GET", hiddenPath, "", 200), "context only")
	require.Contains(t, expect(student, "POST", "/api/content/text/batch", fmt.Sprintf(`{"ids":[%q,%q]}`, textID, hiddenID), 200), "context only")
	expect(teacher, "DELETE", "/api/content/"+hiddenID.String(), "", 409)
	require.Contains(t, expect(teacher, "GET", "/api/courses?search="+code, "", 200), "FORMALLY_USED")
	require.Contains(t, expect(teacher, "GET", pathCourse+"/editor", "", 200), "FORMALLY_USED")
	require.NotContains(t, expect(student, "GET", pathCourse, "", 200), "preset")
	for _, url := range []string{pathCourse + "/pages", "/api/pages/" + page.String()} {
		response := expect(student, "GET", url, "", 200)
		require.Contains(t, response, `"revision":3`)
		require.Contains(t, response, `"chatEnabled":true`)
	}
	require.JSONEq(t, saved, expect(teacher, "PUT", pathCourse+"/editor", save, 200))
	oldKey := key
	key = uuid.NewString()
	require.Contains(t, expect(teacher, "PUT", pathCourse+"/editor", strings.Replace(save, `"expectedRevision":1`, `"expectedRevision":3`, 1), 409), "COURSE_NOT_EDITABLE")
	copied := expect(teacher, "POST", pathCourse+"/copies", fmt.Sprintf(`{"code":%q,"title":"copy","expectedSourceRevision":3}`, code+"-copy"), 201)
	require.Contains(t, copied, `"editable":true`)
	require.NotContains(t, copied, page.String())
	key = oldKey
	require.JSONEq(t, first, expect(teacher, "PUT", repl, target, 200))
	require.Contains(t, expect(teacher, "PUT", repl, fmt.Sprintf(`{"replacementCourseId":%q}`, original), 409), "IDEMPOTENCY_KEY_REUSED")
	require.Contains(t, expect(teacher, "GET", expPath+"/courses", "", 200), "REMOVED")
	removed.Store(false)
	require.Contains(t, expect(teacher, "GET", expPath+"/courses", "", 200), "AVAILABLE")
	studentCourses := expect(student, "GET", expPath+"/courses", "", 200)
	require.NotContains(t, studentCourses, "preset")
	require.Contains(t, studentCourses, `"revision":3`)
	require.Contains(t, studentCourses, `"presentation":`)
	lookup := fmt.Sprintf("/api/chat/course?experimentId=%s&courseId=%s&pageId=%s", exp, course, page)
	body := fmt.Sprintf(`{"courseContext":{"experimentId":%q,"courseId":%q,"pageId":%q}}`, exp, course, page)
	require.JSONEq(t, `{"chatId":null}`, expect(student, "GET", lookup, "", 200))
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { results <- call(student, "POST", "/api/chat", body) }()
	}
	a, b := <-results, <-results
	require.ElementsMatch(t, []int{200, 201}, []int{a.Code, b.Code}, a.Body.String()+b.Body.String())
	require.JSONEq(t, a.Body.String(), b.Body.String())
	var room struct {
		ID uuid.UUID `json:"chatId"`
	}
	require.NoError(t, json.Unmarshal(a.Body.Bytes(), &room))
	path := "/api/chat/" + room.ID.String()
	defer exec("DELETE FROM chats WHERE id=$1", room.ID)
	var sent chat.CreateMessageReturn
	require.NoError(t, json.Unmarshal([]byte(expect(student, "POST", path, `{"content":"hello","preset":"override"}`, 201)), &sent))
	select {
	case preset := <-accepted:
		require.Equal(t, "course-preset", preset)
	case <-time.After(5 * time.Second):
		t.Fatal("upstream never received accepted request")
	}
	expect(teacher, "PUT", expPath+"/status", `{"status":"COMPLETED"}`, 200)
	expect(student, "GET", hiddenPath, "", 404)
	require.Contains(t, expect(student, "POST", path, `{"content":"again"}`, 409), "COURSE_CHAT_READ_ONLY")
	expect(student, "POST", "/api/chat", body, 409)
	close(finish)
	require.Eventually(t, func() bool {
		return strings.Contains(call(student, "GET", path, "").Body.String(), `"errorCode":"COURSE_CHAT_PRESET_UNAVAILABLE"`)
	}, 5*time.Second, 10*time.Millisecond)
	require.Contains(t, expect(student, "GET", "/api/chat/stream/"+sent.ReplyMessageID.String(), "", 200), "COURSE_CHAT_PRESET_UNAVAILABLE")
	expect(student, "GET", "/api/chat/stream/"+sent.Message.ID.String(), "", 404)
	exec("UPDATE pages SET presentation='{}' WHERE id=$1", page)
	require.JSONEq(t, a.Body.String(), expect(student, "GET", lookup, "", 200))
	expect(teacher, "PUT", expPath+"/status", `{"status":"SCHEDULED"}`, 200)
	expect(teacher, "DELETE", expPath+"/courses/"+course.String(), "", 409)
	expect(student, "DELETE", path, "", 204)
}
