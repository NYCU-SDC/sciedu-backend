package materials

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ids used across the save validation tests.
var (
	pg1      = "00000000-0000-4000-8000-000000000001"
	pg2      = "00000000-0000-4000-8000-000000000002"
	textBlk  = "00000000-0000-4000-8000-000000000010"
	qBlk     = "00000000-0000-4000-8000-000000000011"
	qBlk2    = "00000000-0000-4000-8000-000000000012"
	textRes  = "00000000-0000-4000-8000-000000000100"
	qRes     = "00000000-0000-4000-8000-000000000101"
	qRes2    = "00000000-0000-4000-8000-000000000102"
	nodeRG   = "00000000-0000-4000-8000-000000000200"
	nodeTxt  = "00000000-0000-4000-8000-000000000201"
	nodeQ    = "00000000-0000-4000-8000-000000000202"
	nodeQ2   = "00000000-0000-4000-8000-000000000203"
	nodeAnsR = "00000000-0000-4000-8000-000000000204"
)

func mustDoc(t *testing.T, body string) documentInput {
	t.Helper()
	var doc documentInput
	require.NoError(t, json.Unmarshal([]byte(body), &doc), "unmarshal document")
	return doc
}

// A minimal valid single-page document: reading-group + text child + one question.
func onePageDoc() string {
	return fmt.Sprintf(`{
	  "schemaVersion": 2,
	  "code": "c1",
	  "title": "T1",
	  "presentation": {"version":2,"profile":"general","navigation":"stepper","chatAppearance":null},
	  "pages": [{
	    "id": %q,
	    "title": "Page 1",
	    "blocks": [
	      {"id": %q, "type": "TEXT", "resourceId": %q, "required": false},
	      {"id": %q, "type": "QUESTION", "resourceId": %q, "required": true}
	    ],
	    "presentation": {
	      "version": 2,
	      "contextTextIds": [],
	      "layout": {"reading":"stacked","questions":"column"},
	      "nodes": [
	        {"id": %q, "kind":"reading-group", "children":[{"id":%q,"kind":"text","blockId":%q,"format":"markdown"}]},
	        {"id": %q, "kind":"question", "blockId":%q, "label":"Q", "input":{"kind":"text"}}
	      ]
	    }
	  }]
	}`, pg1, textBlk, textRes, qBlk, qRes, nodeRG, nodeTxt, textBlk, nodeQ, qBlk)
}

func unselectedHeader() Course {
	return Course{ID: uuid.New(), Revision: 1, PresetSelection: "UNSELECTED"}
}

func TestValidateAndNormalizeHappyPath(t *testing.T) {
	doc := mustDoc(t, onePageDoc())
	out, err := validateAndNormalize(doc, unselectedHeader())
	require.NoError(t, err)

	require.Len(t, out.pages, 1)
	require.Len(t, out.pages[0].blocks, 2)
	assert.Equal(t, int32(0), out.pages[0].blocks[0].displayOrder)
	assert.Equal(t, "TEXT", out.pages[0].blocks[0].blockType)
	assert.Equal(t, "QUESTION", out.pages[0].blocks[1].blockType)
	assert.ElementsMatch(t, []uuid.UUID{uuid.MustParse(textRes)}, out.textResourceIDs)
	assert.Equal(t, "TEXT", out.questionTypes[uuid.MustParse(qRes)])
	assert.Equal(t, "UNSELECTED", out.presetSelection)
	assert.Nil(t, out.presetID)
}

func TestValidateAndNormalizePresetTriState(t *testing.T) {
	base := mustDoc(t, onePageDoc())

	// Omitted presetId preserves the current SELECTED/preset-x header.
	header := Course{ID: uuid.New(), Revision: 1, PresetSelection: "SELECTED", PresetID: pgtype.Text{String: "preset-x", Valid: true}}
	out, err := validateAndNormalize(base, header)
	require.NoError(t, err)
	assert.Equal(t, "SELECTED", out.presetSelection)
	require.NotNil(t, out.presetID)
	assert.Equal(t, "preset-x", *out.presetID)

	// Explicit null clears to UNSELECTED.
	cleared := mustDoc(t, withPresetID(onePageDoc(), "null"))
	out, err = validateAndNormalize(cleared, header)
	require.NoError(t, err)
	assert.Equal(t, "UNSELECTED", out.presetSelection)
	assert.Nil(t, out.presetID)

	// A value sets SELECTED.
	set := mustDoc(t, withPresetID(onePageDoc(), `"preset-y"`))
	out, err = validateAndNormalize(set, unselectedHeader())
	require.NoError(t, err)
	assert.Equal(t, "SELECTED", out.presetSelection)
	require.NotNil(t, out.presetID)
	assert.Equal(t, "preset-y", *out.presetID)
}

// withPresetID injects a presetId field into a document JSON body so the
// tri-state is exercised through a real json decode.
func withPresetID(body, raw string) string {
	return strings.Replace(body, `"schemaVersion": 2,`, `"schemaVersion": 2,`+"\n  \"presetId\": "+raw+",", 1)
}

func TestValidateAndNormalizeErrors(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(string) string
		wantErr error
	}{
		{
			name: "visible text used as hidden context",
			mutate: func(s string) string {
				return strings.Replace(s, `"contextTextIds": []`, fmt.Sprintf(`"contextTextIds": [%q]`, textRes), 1)
			},
			wantErr: ErrInvalidReference,
		},
		{
			name:    "blank title",
			mutate:  func(s string) string { return strings.Replace(s, `"T1"`, `"   "`, 1) },
			wantErr: ErrInvalidInput,
		},
		{
			name: "duplicate context reference",
			mutate: func(s string) string {
				return strings.Replace(s, `"contextTextIds": []`, fmt.Sprintf(`"contextTextIds": [%q,%q]`, textRes, textRes), 1)
			},
			wantErr: ErrInvalidReference,
		},
		{
			name:    "wrong schema version",
			mutate:  func(s string) string { return strings.ReplaceAll(s, `"schemaVersion": 2`, `"schemaVersion": 1`) },
			wantErr: ErrInvalidInput,
		},
		{
			name:    "duplicate id block equals page",
			mutate:  func(s string) string { return strings.ReplaceAll(s, textBlk, pg1) },
			wantErr: ErrInvalidInput,
		},
		{
			name:    "reading-group not first",
			mutate:  func(s string) string { return strings.ReplaceAll(s, `"kind":"reading-group"`, `"kind":"question-xx"`) },
			wantErr: ErrInvalidTemplate,
		},
		{
			name:    "answer-reference target not preceding",
			mutate:  injectSelfAnswerRef,
			wantErr: ErrInvalidReference,
		},
		{
			name: "resource block without matching node",
			mutate: func(s string) string {
				return strings.ReplaceAll(s, fmt.Sprintf(`{"id":%q,"kind":"text","blockId":%q,"format":"markdown"}`, nodeTxt, textBlk), fmt.Sprintf(`{"id":%q,"kind":"text","blockId":%q,"format":"markdown"}`, nodeTxt, qBlk))
			},
			wantErr: ErrInvalidTemplate,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := mustDoc(t, tt.mutate(onePageDoc()))
			_, err := validateAndNormalize(doc, unselectedHeader())
			assert.ErrorIs(t, err, tt.wantErr)
		})
	}
}

func TestValidateRowLayoutQuestionLimit(t *testing.T) {
	// Three question blocks in a row layout is allowed; four exceeds the limit.
	doc := mustDoc(t, rowLayoutDoc(3))
	_, err := validateAndNormalize(doc, unselectedHeader())
	require.NoError(t, err)

	doc = mustDoc(t, rowLayoutDoc(4))
	_, err = validateAndNormalize(doc, unselectedHeader())
	assert.ErrorIs(t, err, ErrInvalidTemplate)
}

func TestValidateQuestionOrderMismatch(t *testing.T) {
	// Two questions whose block order and node order disagree.
	doc := mustDoc(t, twoQuestionDoc(true))
	_, err := validateAndNormalize(doc, unselectedHeader())
	assert.ErrorIs(t, err, ErrInvalidTemplate)

	doc = mustDoc(t, twoQuestionDoc(false))
	_, err = validateAndNormalize(doc, unselectedHeader())
	require.NoError(t, err)
}

func TestValidateAnswerReferencePrecedingPage(t *testing.T) {
	doc := mustDoc(t, twoPageAnswerRefDoc())
	_, err := validateAndNormalize(doc, unselectedHeader())
	require.NoError(t, err)
}

func rowLayoutDoc(n int) string {
	blocks := ""
	nodes := fmt.Sprintf(`{"id":%q,"kind":"reading-group","children":[{"id":%q,"kind":"text","blockId":%q,"format":"markdown"}]}`, nodeRG, nodeTxt, textBlk)
	for i := 0; i < n; i++ {
		blk := fmt.Sprintf("00000000-0000-4000-8000-0000000003%02d", i)
		node := fmt.Sprintf("00000000-0000-4000-8000-0000000004%02d", i)
		res := fmt.Sprintf("00000000-0000-4000-8000-0000000005%02d", i)
		blocks += fmt.Sprintf(`,{"id":%q,"type":"QUESTION","resourceId":%q,"required":false}`, blk, res)
		nodes += fmt.Sprintf(`,{"id":%q,"kind":"question","blockId":%q,"label":"Q","input":{"kind":"text"}}`, node, blk)
	}
	return fmt.Sprintf(`{
	  "schemaVersion": 2, "code":"c","title":"t",
	  "presentation": {"version":2,"profile":"general","navigation":"stepper","chatAppearance":null},
	  "pages": [{
	    "id": %q, "title":"P",
	    "blocks": [{"id":%q,"type":"TEXT","resourceId":%q,"required":false}%s],
	    "presentation": {"version":2,"contextTextIds":[],"layout":{"reading":"stacked","questions":"row"},"nodes":[%s]}
	  }]
	}`, pg1, textBlk, textRes, blocks, nodes)
}

func twoQuestionDoc(swapNodeOrder bool) string {
	n1, n2 := nodeQ, nodeQ2
	b1, b2 := qBlk, qBlk2
	if swapNodeOrder {
		b1, b2 = qBlk2, qBlk // nodes reference blocks in the opposite order
	}
	return fmt.Sprintf(`{
	  "schemaVersion": 2, "code":"c","title":"t",
	  "presentation": {"version":2,"profile":"general","navigation":"stepper","chatAppearance":null},
	  "pages": [{
	    "id": %q, "title":"P",
	    "blocks": [
	      {"id":%q,"type":"TEXT","resourceId":%q,"required":false},
	      {"id":%q,"type":"QUESTION","resourceId":%q,"required":false},
	      {"id":%q,"type":"QUESTION","resourceId":%q,"required":false}
	    ],
	    "presentation": {"version":2,"contextTextIds":[],"layout":{"reading":"stacked","questions":"column"},"nodes":[
	      {"id":%q,"kind":"reading-group","children":[{"id":%q,"kind":"text","blockId":%q,"format":"markdown"}]},
	      {"id":%q,"kind":"question","blockId":%q,"label":"Q","input":{"kind":"text"}},
	      {"id":%q,"kind":"question","blockId":%q,"label":"Q","input":{"kind":"text"}}
	    ]}
	  }]
	}`, pg1, textBlk, textRes, qBlk, qRes, qBlk2, qRes2, nodeRG, nodeTxt, textBlk, n1, b1, n2, b2)
}

func twoPageAnswerRefDoc() string {
	return fmt.Sprintf(`{
	  "schemaVersion": 2, "code":"c","title":"t",
	  "presentation": {"version":2,"profile":"general","navigation":"stepper","chatAppearance":null},
	  "pages": [
	    {
	      "id": %q, "title":"P1",
	      "blocks": [
	        {"id":%q,"type":"TEXT","resourceId":%q,"required":false},
	        {"id":%q,"type":"QUESTION","resourceId":%q,"required":false}
	      ],
	      "presentation": {"version":2,"contextTextIds":[],"layout":{"reading":"stacked","questions":"column"},"nodes":[
	        {"id":%q,"kind":"reading-group","children":[{"id":%q,"kind":"text","blockId":%q,"format":"markdown"}]},
	        {"id":%q,"kind":"question","blockId":%q,"label":"Q","input":{"kind":"text"}}
	      ]}
	    },
	    {
	      "id": %q, "title":"P2",
	      "blocks": [{"id":%q,"type":"TEXT","resourceId":%q,"required":false}],
	      "presentation": {"version":2,"contextTextIds":[],"layout":{"reading":"stacked","questions":"column"},"nodes":[
	        {"id":%q,"kind":"reading-group","children":[{"id":%q,"kind":"text","blockId":%q,"format":"markdown"}]},
	        {"id":%q,"kind":"answer-reference","display":"single","title":"ref","references":[{"pageId":%q,"questionBlockId":%q}]}
	      ]}
	    }
	  ]
	}`,
		pg1, textBlk, textRes, qBlk, qRes, nodeRG, nodeTxt, textBlk, nodeQ, qBlk,
		pg2, "00000000-0000-4000-8000-000000000020", "00000000-0000-4000-8000-000000000120",
		"00000000-0000-4000-8000-000000000210", "00000000-0000-4000-8000-000000000211", "00000000-0000-4000-8000-000000000020",
		nodeAnsR, pg1, qBlk)
}

// injectSelfAnswerRef targets a QUESTION block on the same page (must fail the preceding-page rule).
func injectSelfAnswerRef(s string) string {
	ref := fmt.Sprintf(`,{"id":%q,"kind":"answer-reference","display":"single","title":"r","references":[{"pageId":%q,"questionBlockId":%q}]}`, nodeAnsR, pg1, qBlk)
	// Insert the answer-reference right after the reading-group, before questions.
	marker := fmt.Sprintf(`{"id": %q, "kind":"reading-group", "children":[{"id":%q,"kind":"text","blockId":%q,"format":"markdown"}]}`, nodeRG, nodeTxt, textBlk)
	return strings.ReplaceAll(s, marker, marker+ref)
}

func TestQuestionInputContract(t *testing.T) {
	for _, tc := range []struct{ name, raw, want string }{
		{"choice", `{"kind":"choice"}`, "CHOICE"},
		{"text-choice", `{"kind":"text-choice","options":["是","否"]}`, "TEXT"},
		{"duplicate", `{"kind":"text-choice","options":["A","A"]}`, ""},
		{"short", `{"kind":"text-choice","options":["A"]}`, ""},
		{"oversized option", `{"kind":"text-choice","options":["A","` + strings.Repeat("測", 101) + `"]}`, ""},
		{"extra options", `{"kind":"choice","options":["A","B"]}`, ""},
		{"unknown", `{"kind":"essay"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := mustDoc(t, strings.Replace(onePageDoc(), `{"kind":"text"}`, tc.raw, 1))
			got, err := validateAndNormalize(doc, unselectedHeader())
			if tc.want == "" {
				require.ErrorIs(t, err, ErrInvalidInputType)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got.questionTypes[uuid.MustParse(qRes)])
		})
	}
}
