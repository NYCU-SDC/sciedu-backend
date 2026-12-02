package chat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sciedu-backend/internal/auth"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestCreateMessagePassesPresetUnchanged(t *testing.T) {
	chatID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	userID := uuid.MustParse("22222222-2222-2222-2222-222222222222")

	tests := []struct {
		name       string
		body       string
		wantPreset string
	}{
		{name: "passes preset", body: `{"content":"hello","preset":"default-agents"}`, wantPreset: "default-agents"},
		{name: "uses the server default when omitted", body: `{"content":"hello"}`, wantPreset: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeHandlerStore{}
			handler := NewHandler(store, zap.NewNop())
			mux := http.NewServeMux()
			handler.RegisterRoutes(mux, nil, nil)
			protected := auth.NewMiddleware(fakeAccessTokenVerifier{userID: userID}, zap.NewNop()).HandlerFunc(mux.ServeHTTP)

			req := httptest.NewRequest(http.MethodPost, "/api/chat/"+chatID.String(), strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			req.AddCookie(&http.Cookie{Name: "access_token", Value: "test-token"})
			rec := httptest.NewRecorder()

			protected(rec, req)

			require.Equal(t, http.StatusCreated, rec.Code)
			require.Equal(t, tt.wantPreset, store.preset)
		})
	}
}

func TestWriteSSEDataWritesTypedAgentEvent(t *testing.T) {
	recorder := httptest.NewRecorder()
	index := int32(0)

	err := writeSSEData(recorder, recorder, agentChunk(AgentEvent{
		Type:  AgentEventDelta,
		Index: &index,
		Delta: "光合作用",
	}))

	require.NoError(t, err)
	require.Equal(t, "data: {\"type\":\"delta\",\"index\":0,\"delta\":\"光合作用\"}\n\n", recorder.Body.String())
}

type fakeHandlerStore struct {
	Store
	preset string
}

func (f *fakeHandlerStore) CreateChat(context.Context, uuid.UUID) (uuid.UUID, error) {
	return uuid.Nil, nil
}

func (f *fakeHandlerStore) GetChat(context.Context, uuid.UUID, uuid.UUID) (Chat, []MessageReturn, error) {
	return Chat{}, nil, nil
}

func (f *fakeHandlerStore) CreateMessage(_ context.Context, _ uuid.UUID, _ uuid.UUID, _ string, _ uuid.UUID, preset string) (CreateMessageReturn, error) {
	f.preset = preset
	return CreateMessageReturn{Message: MessageReturn{ID: uuid.New(), CreatedAt: time.Now()}}, nil
}

func (f *fakeHandlerStore) Stream(context.Context, uuid.UUID, uuid.UUID) (bool, <-chan StreamChunk, <-chan error, func()) {
	return false, nil, nil, func() {}
}

func (f *fakeHandlerStore) ValidatePreviousID(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error {
	return nil
}

func (f *fakeHandlerStore) ListChats(context.Context, uuid.UUID, int32, int32) (ChatPage, error) {
	return ChatPage{}, nil
}

func (f *fakeHandlerStore) DeleteChat(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}

type fakeAccessTokenVerifier struct {
	userID uuid.UUID
}

func (f fakeAccessTokenVerifier) VerifyAccessToken(string) (auth.AccessTokenClaims, error) {
	return auth.AccessTokenClaims{UserID: f.userID, ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func TestCreateChatRequestCompatibility(t *testing.T) {
	h := NewHandler(&fakeHandlerStore{}, zap.NewNop())
	for _, tt := range []struct {
		name, body string
		want       int
	}{
		{"empty", "", 201}, {"general", "{}", 201}, {"null", "null", 400}, {"null scope", `{"courseContext":null}`, 400}, {"incomplete scope", `{"courseContext":{}}`, 400}, {"extra property", `{"preset":"wrong"}`, 400}, {"two documents", "{} {}", 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/api/chat", strings.NewReader(tt.body))
			req = req.WithContext(auth.ContextWithUserID(t.Context(), uuid.New()))
			w := httptest.NewRecorder()
			h.CreateChat(w, req)
			require.Equal(t, tt.want, w.Code)
			if tt.want == 201 {
				require.JSONEq(t, `{"chatId":"00000000-0000-0000-0000-000000000000"}`, w.Body.String())
			} else {
				require.Equal(t, "application/problem+json", w.Header().Get("Content-Type"))
			}
		})
	}
}
