package content

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sciedu-backend/internal/auth"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestScopedResourceReadsDenyBeforeQuery(t *testing.T) {
	resourceID := uuid.NewString()
	for _, tt := range []struct {
		name   string
		actor  uuid.UUID
		roles  contentRoleQuerier
		status int
	}{
		{"no session", uuid.Nil, nil, http.StatusUnauthorized},
		{"no active role", uuid.New(), nil, http.StatusForbidden},
		{"student without current experiment", uuid.New(), contentRoleQuerier{auth.STUDENT}, http.StatusNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			access := auth.ResourceVisibility{
				Roles:             tt.roles,
				CurrentExperiment: func(context.Context, uuid.UUID) (uuid.UUID, error) { return uuid.Nil, nil },
			}
			h := NewHandler(&fakeHandlerService{}, nil).WithVisibility(NewVisibleResources(nil, access, nil))
			mux := http.NewServeMux()
			h.RegisterRoutes(mux, nil, auth.NewAuthorizer(tt.roles, nil))
			for _, endpoint := range []struct {
				method, path, body string
				collection         bool
			}{
				{http.MethodGet, "/api/content/text/" + resourceID, "", false},
				{http.MethodGet, "/api/content/media/" + resourceID, "", false},
				{http.MethodGet, "/api/content/text", "", true},
				{http.MethodPost, "/api/content/text/batch", `{"ids":["` + resourceID + `"]}`, false},
			} {
				req := httptest.NewRequest(endpoint.method, endpoint.path, strings.NewReader(endpoint.body))
				if tt.actor != uuid.Nil {
					req = req.WithContext(auth.ContextWithUserID(req.Context(), tt.actor))
				}
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				want := tt.status
				if endpoint.collection && want == http.StatusNotFound {
					want = http.StatusOK
					require.NotContains(t, rec.Body.String(), resourceID)
				}
				require.Equal(t, want, rec.Code, "%s %s: %s", endpoint.method, endpoint.path, rec.Body.String())
			}
		})
	}
}
