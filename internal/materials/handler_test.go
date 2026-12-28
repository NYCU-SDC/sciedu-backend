package materials

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sciedu-backend/internal/auth"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestSaveEditorEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"oversize before JSON decoding", strings.Repeat(" ", maxDocumentBytes+1), 413},
		{"at limit reaches JSON decoding", strings.Repeat(" ", maxDocumentBytes), 400},
		{"missing revision", `{"document":{"pages":[]}}`, 400},
		{"missing page array", `{"expectedRevision":1,"document":{}}`, 400},
		{"read-only status", `{"expectedRevision":1,"document":{"pages":[],"status":"PUBLISHED"}}`, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "/api/courses/test/editor", strings.NewReader(tc.body))
			req.SetPathValue("id", uuid.NewString())
			req.Header.Set("Idempotency-Key", uuid.NewString())
			req = req.WithContext(auth.ContextWithUserID(req.Context(), uuid.New()))
			w := httptest.NewRecorder()
			NewHandler(nil, nil).SaveEditor(w, req)
			require.Equal(t, tc.status, w.Code)
			require.Contains(t, w.Header().Get("Content-Type"), "application/problem+json")
			if tc.status == 413 {
				require.Contains(t, w.Body.String(), "DOCUMENT_TOO_LARGE")
			}
		})
	}
}
