package materials

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

type copyRequest struct {
	ExpectedSourceRevision int64  `json:"expectedSourceRevision"`
	Code                   string `json:"code"`
	Title                  string `json:"title"`
}

func (r copyRequest) validate() error {
	if l := utf8.RuneCountInString(r.Code); strings.TrimSpace(r.Code) == "" || l > 100 {
		return fmt.Errorf("%w: code length out of range", ErrInvalidInput)
	}
	if l := utf8.RuneCountInString(r.Title); strings.TrimSpace(r.Title) == "" || l > 200 {
		return fmt.Errorf("%w: title length out of range", ErrInvalidInput)
	}
	return nil
}

type idMaps struct {
	page  map[uuid.UUID]uuid.UUID
	block map[uuid.UUID]uuid.UUID
}

// remapPagePresentation rewrites a copied page's presentation: fresh node ids,
// blockId/answer-reference targets follow the maps; contextTextIds (shared
// content) are left untouched.
func remapPagePresentation(raw []byte, maps idMaps) ([]byte, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidPresentation, err)
	}
	nodes, ok := root["nodes"].([]any)
	if ok {
		remapped, err := remapNodes(nodes, maps)
		if err != nil {
			return nil, err
		}
		root["nodes"] = remapped
	}
	return json.Marshal(root)
}

func remapNodes(nodes []any, maps idMaps) ([]any, error) {
	for _, raw := range nodes {
		node, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if _, has := node["id"]; has {
			node["id"] = uuid.NewString()
		}
		if bid, ok := node["blockId"].(string); ok {
			mapped, err := mapUUID(bid, maps.block)
			if err != nil {
				return nil, err
			}
			node["blockId"] = mapped
		}
		if refs, ok := node["references"].([]any); ok {
			if err := remapReferences(refs, maps); err != nil {
				return nil, err
			}
		}
		if children, ok := node["children"].([]any); ok {
			if _, err := remapNodes(children, maps); err != nil {
				return nil, err
			}
		}
	}
	return nodes, nil
}

func remapReferences(refs []any, maps idMaps) error {
	for _, raw := range refs {
		ref, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if pid, ok := ref["pageId"].(string); ok {
			mapped, err := mapUUID(pid, maps.page)
			if err != nil {
				return err
			}
			ref["pageId"] = mapped
		}
		if qbid, ok := ref["questionBlockId"].(string); ok {
			mapped, err := mapUUID(qbid, maps.block)
			if err != nil {
				return err
			}
			ref["questionBlockId"] = mapped
		}
	}
	return nil
}

func mapUUID(s string, m map[uuid.UUID]uuid.UUID) (string, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return "", fmt.Errorf("%w: malformed id %q in presentation", ErrInvalidPresentation, s)
	}
	mapped, ok := m[id]
	if !ok {
		return "", fmt.Errorf("%w: presentation references unknown id %s", ErrInvalidReference, id)
	}
	return mapped.String(), nil
}
