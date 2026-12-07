//go:build integration

package experiment

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sciedu-backend/internal/auth"
	"sciedu-backend/internal/chat"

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
	course := seedAssignmentCourse(t, db, CourseStatusPUBLISHED)
	page := uuid.New()
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := db.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	exec("UPDATE courses SET preset_selection='SELECTED',preset_id='course-preset' WHERE id=$1", course)
	exec(`INSERT INTO pages(id,course_id,title,display_order,presentation) VALUES($1,$2,'chat',0,'{"chatEnabled":true}')`, page, course)
	defer exec("DELETE FROM pages WHERE id=$1", page)
	exec("INSERT INTO experiment_courses(experiment_id,course_id) VALUES ($1,$2)", exp, original)
	exec("INSERT INTO experiment_participants(experiment_id,user_id) VALUES ($1,$2)", exp, student)
	accepted := make(chan string, 1)
	finish := make(chan struct{})
	stop := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/presets":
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
	NewHandler(NewServiceWithRoles(NewStore(db), roles, logger).WithPresetCatalog(provider.PresetIDs), logger).RegisterRoutes(mux, set, az)
	chat.NewHandler(chat.NewService(db, provider, chat.New(db), chat.NewStreamHub(), logger), logger).RegisterRoutes(mux, set, az)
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
	expPath := "/api/experiments/" + exp.String()
	repl := expPath + "/courses/" + original.String() + "/replacement"
	target := fmt.Sprintf(`{"replacementCourseId":%q}`, course)
	expect(student, "GET", "/api/chat/presets", "", 403)
	require.Contains(t, expect(teacher, "GET", "/api/chat/presets", "", 200), "course-preset")
	exec("INSERT INTO experiment_courses(experiment_id,course_id) VALUES ($1,$2)", exp, course)
	require.Contains(t, expect(teacher, "PUT", repl, target, 409), "ASSIGNMENT_CONFLICT")
	var count int
	require.NoError(t, db.QueryRow(t.Context(), "SELECT count(*) FROM experiment_courses WHERE experiment_id=$1", exp).Scan(&count))
	require.Equal(t, 2, count)
	exec("DELETE FROM experiment_courses WHERE experiment_id=$1 AND course_id=$2", exp, course)
	first := expect(teacher, "PUT", repl, target, 200)
	expect(teacher, "PUT", expPath+"/status", `{"status":"ACTIVE"}`, 200)
	var frozen bool
	require.NoError(t, db.QueryRow(t.Context(), `SELECT e.activation_history_state='ACTIVATED' AND e.first_activated_at IS NOT NULL AND c.usage_state='USED' AND c.first_used_at=e.first_activated_at FROM experiments e JOIN experiment_courses ec ON ec.experiment_id=e.id JOIN courses c ON c.id=ec.course_id WHERE e.id=$1`, exp).Scan(&frozen))
	require.True(t, frozen)
	require.JSONEq(t, first, expect(teacher, "PUT", repl, target, 200))
	require.Contains(t, expect(teacher, "PUT", repl, fmt.Sprintf(`{"replacementCourseId":%q}`, original), 409), "IDEMPOTENCY_KEY_REUSED")
	require.Contains(t, expect(teacher, "GET", expPath+"/courses", "", 200), "AVAILABLE")
	require.NotContains(t, expect(student, "GET", expPath+"/courses", "", 200), "preset")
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
