package materials

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestLegacyProjection(t *testing.T) {
	for _, tc := range []struct {
		name, code, config, reading, questions string
		count                                  int
		invalid                                bool
	}{
		{"SciArg", "scientific-argumentation-dark-room", `{"version":1,"stage":"initial","chatEnabled":true,"textChoices":{"0":["A","B"]}}`, "split", "row", 1, false},
		{"CCM", "ccm-heart-and-blood", `{"version":1,"stage":"ccm-initial","chatEnabled":false,"mentalSet":1}`, "stacked", "column", 4, false},
		{"SciArg overflow", "scientific-argumentation-dark-room", `{"version":1,"stage":"initial","chatEnabled":false}`, "", "", 4, true},
		{"unsupported simulation", "ccm-heart-and-blood-v2", `{"version":1,"stage":"ccm-observation","chatEnabled":false,"simulationId":"ccm-heart-v2"}`, "", "", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := uuid.New()
			p := documentParts{header: Course{ID: uuid.New(), Title: "course", Code: tc.code, PresetSelection: "LEGACY_UNCONFIRMED"}, pages: []ListPagesForDocumentRow{{ID: page, Title: "page"}}}
			addText := func(order int32, text string) uuid.UUID {
				id := uuid.New()
				p.contents = append(p.contents, textContent(id, text))
				p.blocks = append(p.blocks, PageBlock{ID: uuid.New(), PageID: page, ContentID: pgUUID(id), DisplayOrder: order})
				return id
			}
			addText(0, "reading")
			for i := 0; i < tc.count; i++ {
				order := int32(100 + i*10)
				addText(order, "label")
				id := uuid.New()
				p.question = append(p.question, ListQuestionsByIDsRow{ID: id, Type: "TEXT"})
				p.blocks = append(p.blocks, PageBlock{ID: uuid.New(), PageID: page, QuestionID: pgUUID(id), DisplayOrder: order + 1})
			}
			hidden := addText(200, "hidden")
			addText(201, tc.config)
			again := p
			again.pages = append([]ListPagesForDocumentRow(nil), p.pages...)
			err := projectLegacy(&p)
			if tc.invalid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NoError(t, projectLegacy(&again))
			require.Equal(t, p.pages, again.pages)
			require.Len(t, p.blocks, 1+tc.count)
			var pres pagePresLite
			require.NoError(t, json.Unmarshal(p.pages[0].Presentation, &pres))
			require.Equal(t, []uuid.UUID{hidden}, pres.ContextTextIDs)
			require.Contains(t, string(p.pages[0].Presentation), tc.reading)
			require.Equal(t, tc.questions, pres.Layout.Questions)
			require.Equal(t, "LEGACY_UNCONFIRMED", p.header.PresetSelection)
		})
	}
}
