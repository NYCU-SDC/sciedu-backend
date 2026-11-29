package materials

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// publishParts builds a minimal assembleable native-v2 snapshot: one page with a
// single TEXT block, overridable course/page presentation.
func publishParts(coursePres, pagePres string, presetSelection string) documentParts {
	pageID := uuid.New()
	textBlk := uuid.New()
	textRes := uuid.New()
	return documentParts{
		header: Course{
			ID:              uuid.New(),
			Presentation:    []byte(coursePres),
			PresetSelection: presetSelection,
			Status:          CourseStatusDRAFT,
		},
		pages: []ListPagesForDocumentRow{{
			ID:           pageID,
			Title:        "P1",
			DisplayOrder: 0,
			Presentation: []byte(pagePres),
		}},
		blocks:   []PageBlock{{ID: textBlk, PageID: pageID, ContentID: pgUUID(textRes)}},
		contents: []Content{textContent(textRes, "body")},
	}
}

const validCoursePres = `{"version":2,"profile":"general"}`

func readingPage(chatEnabled bool) string {
	ce := "false"
	if chatEnabled {
		ce = "true"
	}
	return `{"version":2,"chatEnabled":` + ce + `,"contextTextIds":[],"nodes":[` +
		`{"id":"` + uuid.NewString() + `","kind":"reading-group","children":[{"id":"` + uuid.NewString() + `","kind":"text","blockId":"` + uuid.NewString() + `","format":"markdown"}]}]}`
}

func TestValidatePublishHappyPath(t *testing.T) {
	warnings, err := validatePublish(publishParts(validCoursePres, readingPage(false), "UNSELECTED"))
	require.NoError(t, err)
	assert.Empty(t, warnings)
}

func TestValidatePublishChatPageWithPreset(t *testing.T) {
	_, err := validatePublish(publishParts(validCoursePres, readingPage(true), "SELECTED"))
	require.NoError(t, err)
}

func TestValidatePublishErrors(t *testing.T) {
	tests := []struct {
		name       string
		coursePres string
		pagePres   string
		preset     string
		noPages    bool
		wantErr    error
	}{
		{name: "no pages", coursePres: validCoursePres, noPages: true, wantErr: ErrInvalidPresentation},
		{name: "empty page", coursePres: validCoursePres, pagePres: `{"version":2,"chatEnabled":false,"nodes":[]}`, preset: "UNSELECTED", wantErr: ErrInvalidPresentation},
		{name: "unsupported profile", coursePres: `{"version":2,"profile":"xyz"}`, pagePres: readingPage(false), preset: "UNSELECTED", wantErr: ErrInvalidPresentation},
		{name: "chat without preset", coursePres: validCoursePres, pagePres: readingPage(true), preset: "UNSELECTED", wantErr: ErrPresetNotAvailable},
		{
			name: "unknown simulation", coursePres: validCoursePres, preset: "UNSELECTED",
			pagePres: `{"version":2,"chatEnabled":false,"nodes":[{"id":"` + uuid.NewString() + `","kind":"reading-group","children":[{"id":"` + uuid.NewString() + `","kind":"simulation","simulationId":"bogus-v9"}]}]}`,
			wantErr:  ErrInvalidReference,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parts := publishParts(tt.coursePres, tt.pagePres, tt.preset)
			if tt.noPages {
				parts.pages = nil
				parts.blocks = nil
			}
			_, err := validatePublish(parts)
			assert.ErrorIs(t, err, tt.wantErr)
		})
	}
}

func TestValidatePublishLegacyRejected(t *testing.T) {
	// No course presentation => assembleDocument reports unsupported version.
	_, err := validatePublish(documentParts{header: Course{ID: uuid.New()}})
	assert.ErrorIs(t, err, ErrUnsupportedVersion)
}
