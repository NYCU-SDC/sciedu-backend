package materials

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func pgUUID(id uuid.UUID) pgtype.UUID {
	return pgtype.UUID{Bytes: [16]byte(id), Valid: true}
}

func textContent(id uuid.UUID, body string) Content {
	return Content{ID: id, Type: "TEXT", Content: body}
}

func TestAssembleDocumentLegacyWithoutPresentation(t *testing.T) {
	_, err := assembleDocument(documentParts{header: Course{ID: uuid.New()}})
	assert.ErrorIs(t, err, ErrUnsupportedVersion)
}

func TestAssembleDocumentClassifiesBlocksAndDedupesResources(t *testing.T) {
	courseID := uuid.New()
	pageID := uuid.New()
	textID := uuid.New()
	mediaID := uuid.New()
	questionID := uuid.New()
	ctxTextID := uuid.New()

	parts := documentParts{
		usage: "NEVER_USED",
		header: Course{
			ID:              courseID,
			Code:            "demo",
			Title:           "Demo",
			Status:          CourseStatusDRAFT,
			Revision:        3,
			Presentation:    []byte(`{"version":2,"profile":"general"}`),
			PresetSelection: "UNSELECTED",
		},
		pages: []ListPagesForDocumentRow{{
			ID:           pageID,
			Title:        "Page 1",
			DisplayOrder: 0,
			Presentation: []byte(`{"version":2,"contextTextIds":["` + ctxTextID.String() + `"]}`),
		}},
		blocks: []PageBlock{
			{ID: uuid.New(), PageID: pageID, ContentID: pgUUID(textID), DisplayOrder: 0},
			{ID: uuid.New(), PageID: pageID, ContentID: pgUUID(mediaID), DisplayOrder: 1},
			{ID: uuid.New(), PageID: pageID, QuestionID: pgUUID(questionID), Required: true, DisplayOrder: 2},
		},
		media: map[uuid.UUID]mediaResource{mediaID: {MIMEType: "image/png", SizeBytes: 543, Width: 32, Height: 24}},
		contents: []Content{
			textContent(textID, "body text"),
			{ID: mediaID, Type: "MEDIA", Content: "/files/x.png"},
			textContent(ctxTextID, "context text"),
		},
		question: []ListQuestionsByIDsRow{{ID: questionID, Content: "Q?", Type: "CHOICE"}},
		options: []ListOptionsByQuestionIDsRow{
			{ID: uuid.New(), QuestionID: questionID, Content: "A", Label: "a"},
			{ID: uuid.New(), QuestionID: questionID, Content: "B", Label: "b"},
		},
	}

	doc, err := assembleDocument(parts)
	require.NoError(t, err)

	assert.Equal(t, 2, doc.SchemaVersion)
	assert.Equal(t, int64(3), doc.Revision)
	assert.True(t, doc.Editable)
	assert.Nil(t, doc.EditBlockedReason)
	assert.Equal(t, "UNSELECTED", doc.Preset.Selection)
	assert.Nil(t, doc.Preset.PresetID)

	require.Len(t, doc.Pages, 1)
	require.Len(t, doc.Pages[0].Blocks, 3)
	assert.Equal(t, "TEXT", doc.Pages[0].Blocks[0].Type)
	assert.Equal(t, textID, doc.Pages[0].Blocks[0].ResourceID)
	assert.Equal(t, "MEDIA", doc.Pages[0].Blocks[1].Type)
	assert.Equal(t, "QUESTION", doc.Pages[0].Blocks[2].Type)
	assert.True(t, doc.Pages[0].Blocks[2].Required)

	// Both the block TEXT and the page's context TEXT are hydrated.
	assert.Len(t, doc.Resources.Texts, 2)
	assert.Len(t, doc.Resources.Media, 1)
	assert.Equal(t, mediaURLPrefix+mediaID.String(), doc.Resources.Media[0].URL)
	require.Len(t, doc.Resources.Questions, 1)
	assert.Len(t, doc.Resources.Questions[0].Options, 2)
}

func TestAssembleDocumentSelectedPresetLeavesAvailabilityToService(t *testing.T) {
	doc, err := assembleDocument(documentParts{
		usage: "NEVER_USED",
		header: Course{
			ID:              uuid.New(),
			Presentation:    []byte(`{"version":2}`),
			PresetSelection: "SELECTED",
			PresetID:        pgtype.Text{String: "preset-x", Valid: true},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, doc.Preset.PresetID)
	assert.Equal(t, "preset-x", *doc.Preset.PresetID)
	// Availability is computed by the service against the catalog, not by assembly.
	assert.Nil(t, doc.Preset.Availability)
}

func TestDocumentEditability(t *testing.T) {
	for _, tt := range []struct{ usage, reason string }{
		{"NEVER_USED", ""}, {"USED", "FORMALLY_USED"}, {"UNKNOWN", "LEGACY_USAGE_UNCONFIRMED"}, {"", "LEGACY_USAGE_UNCONFIRMED"},
	} {
		t.Run(tt.usage, func(t *testing.T) {
			editable, reason := projectEditability(tt.usage)
			require.Equal(t, tt.reason == "", editable)
			if editable {
				require.Nil(t, reason)
				return
			}
			require.NotNil(t, reason)
			require.Equal(t, tt.reason, *reason)
		})
	}
}

func TestAssembleDocumentMissingContentReferenceFails(t *testing.T) {
	pageID := uuid.New()
	_, err := assembleDocument(documentParts{
		usage:  "NEVER_USED",
		header: Course{ID: uuid.New(), Presentation: []byte(`{"version":2}`), PresetSelection: "UNSELECTED"},
		pages:  []ListPagesForDocumentRow{{ID: pageID}},
		blocks: []PageBlock{{ID: uuid.New(), PageID: pageID, ContentID: pgUUID(uuid.New())}},
	})
	assert.ErrorIs(t, err, ErrInvalidReference)
}

func TestEditorCountsHydratedQuestionText(t *testing.T) {
	id, text := uuid.New(), uuid.New()
	content := map[uuid.UUID]Content{text: textContent(text, strings.Repeat("x", maxHydratedTextBytes-3))}
	for _, tc := range []struct {
		kind     string
		tooLarge bool
	}{{"TEXT", false}, {"CHOICE", true}} {
		t.Run(tc.kind, func(t *testing.T) {
			got, err := buildResources(nil, content, map[uuid.UUID][]questionOption{id: {{Label: "A", Content: "B"}}}, []ListQuestionsByIDsRow{{ID: id, Type: tc.kind, Content: "題"}}, map[uuid.UUID]struct{}{text: {}}, nil, map[uuid.UUID]struct{}{id: {}})
			if tc.tooLarge {
				require.ErrorIs(t, err, ErrDocumentTooLarge)
				return
			}
			require.NoError(t, err)
			require.Empty(t, got.Questions[0].Options)
		})
	}
}
