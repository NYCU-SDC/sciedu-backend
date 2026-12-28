package materials

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemapPagePresentation(t *testing.T) {
	oldPage := uuid.New()
	newPage := uuid.New()
	oldTextBlk := uuid.New()
	newTextBlk := uuid.New()
	oldQBlk := uuid.New()
	newQBlk := uuid.New()
	ctxText := uuid.New() // shared content id, must stay
	oldNodeRG := uuid.New()
	oldNodeTxt := uuid.New()
	oldNodeAns := uuid.New()

	raw := []byte(`{
	  "version": 2,
	  "contextTextIds": ["` + ctxText.String() + `"],
	  "layout": {"reading":"stacked","questions":"column"},
	  "nodes": [
	    {"id":"` + oldNodeRG.String() + `","kind":"reading-group","children":[
	      {"id":"` + oldNodeTxt.String() + `","kind":"text","blockId":"` + oldTextBlk.String() + `","format":"markdown"}
	    ]},
	    {"id":"` + oldNodeAns.String() + `","kind":"answer-reference","display":"single","title":"r","references":[
	      {"pageId":"` + oldPage.String() + `","questionBlockId":"` + oldQBlk.String() + `"}
	    ]}
	  ]
	}`)

	maps := idMaps{
		page:  map[uuid.UUID]uuid.UUID{oldPage: newPage},
		block: map[uuid.UUID]uuid.UUID{oldTextBlk: newTextBlk, oldQBlk: newQBlk},
	}

	out, err := remapPagePresentation(raw, maps)
	require.NoError(t, err)

	var got map[string]any
	require.NoError(t, json.Unmarshal(out, &got))

	// contextTextIds (shared content) unchanged.
	ctxIDs := got["contextTextIds"].([]any)
	assert.Equal(t, ctxText.String(), ctxIDs[0])

	nodes := got["nodes"].([]any)
	rg := nodes[0].(map[string]any)
	// node id regenerated.
	assert.NotEqual(t, oldNodeRG.String(), rg["id"])
	_, err = uuid.Parse(rg["id"].(string))
	assert.NoError(t, err)

	child := rg["children"].([]any)[0].(map[string]any)
	assert.NotEqual(t, oldNodeTxt.String(), child["id"])
	assert.Equal(t, newTextBlk.String(), child["blockId"]) // blockId remapped

	ans := nodes[1].(map[string]any)
	ref := ans["references"].([]any)[0].(map[string]any)
	assert.Equal(t, newPage.String(), ref["pageId"])          // answer-ref page remapped
	assert.Equal(t, newQBlk.String(), ref["questionBlockId"]) // answer-ref block remapped
}

func TestRemapPagePresentationUnknownReference(t *testing.T) {
	stray := uuid.New()
	raw := []byte(`{"nodes":[{"id":"` + uuid.NewString() + `","kind":"text","blockId":"` + stray.String() + `"}]}`)
	_, err := remapPagePresentation(raw, idMaps{page: map[uuid.UUID]uuid.UUID{}, block: map[uuid.UUID]uuid.UUID{}})
	assert.ErrorIs(t, err, ErrInvalidReference)
}

func TestCopyRequestValidate(t *testing.T) {
	assert.ErrorIs(t, copyRequest{Code: "", Title: "t"}.validate(), ErrInvalidInput)
	assert.ErrorIs(t, copyRequest{Code: "c", Title: ""}.validate(), ErrInvalidInput)
	assert.NoError(t, copyRequest{Code: "c", Title: "t"}.validate())
	assert.ErrorIs(t, copyRequest{Code: "   ", Title: "t"}.validate(), ErrInvalidInput)
	assert.ErrorIs(t, copyRequest{Code: "c", Title: "   "}.validate(), ErrInvalidInput)
}
