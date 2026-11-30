package materials

import (
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
)

// Document limits enforced on save (spec §5-D). Oversize payloads return 413
// DOCUMENT_TOO_LARGE; everything else that is merely malformed returns 422.
const (
	maxDocumentBytes   = 5 * 1024 * 1024
	maxPages           = 500
	maxBlocksPerPage   = 1000
	maxNodesPerPage    = 1000
	maxContextTextIDs  = 100
	maxQuestionsPerRow = 3
)

// saveRequest is the PUT /editor body: an expected revision plus the full
// replacement document.
type saveRequest struct {
	ExpectedRevision int64         `json:"expectedRevision"`
	Document         documentInput `json:"document"`
}

type documentInput struct {
	SchemaVersion int             `json:"schemaVersion"`
	Code          string          `json:"code"`
	Title         string          `json:"title"`
	Description   *string         `json:"description"`
	Presentation  json.RawMessage `json:"presentation"`
	// PresetID is tri-state: absent preserves the current selection, explicit
	// null clears it to UNSELECTED, a value sets SELECTED. A pointer to
	// RawMessage distinguishes "absent" (nil) from "null" (non-nil "null").
	PresetID *json.RawMessage `json:"presetId"`
	Pages    []pageInput      `json:"pages"`
}

type pageInput struct {
	ID           uuid.UUID       `json:"id"`
	Title        string          `json:"title"`
	Blocks       []blockInput    `json:"blocks"`
	Presentation json.RawMessage `json:"presentation"`
}

type blockInput struct {
	ID         uuid.UUID `json:"id"`
	ResourceID uuid.UUID `json:"resourceId"`
	Type       string    `json:"type"`
	Required   bool      `json:"required"`
}

// pageNodeLite is a structural view of a presentation node: just enough to
// validate template order/cardinality and block↔node correspondence without
// modelling the full discriminated union. The node tree itself is stored as
// opaque JSONB passthrough.
type pageNodeLite struct {
	ID           uuid.UUID       `json:"id"`
	Kind         string          `json:"kind"`
	Display      string          `json:"display"`
	BlockID      *uuid.UUID      `json:"blockId"`
	SimulationID string          `json:"simulationId"`
	References   []answerRefLite `json:"references"`
	Children     []pageNodeLite  `json:"children"`
}

type answerRefLite struct {
	PageID          uuid.UUID `json:"pageId"`
	QuestionBlockID uuid.UUID `json:"questionBlockId"`
}

type pagePresLite struct {
	ContextTextIDs []uuid.UUID    `json:"contextTextIds"`
	Layout         pageLayoutLite `json:"layout"`
	Nodes          []pageNodeLite `json:"nodes"`
}

type pageLayoutLite struct {
	Questions string `json:"questions"`
}

// normalizedDoc is the validated, store-ready form of a save request.
type normalizedDoc struct {
	code            string
	title           string
	description     *string
	presentation    []byte
	presetSelection string
	presetID        *string // nil means NULL in storage
	presetChanged   bool    // true when a SELECTED preset differs from the course's current one
	pages           []normalizedPage
	textResourceIDs []uuid.UUID
	mediaResource   []uuid.UUID
	questionIDs     []uuid.UUID
}

type normalizedPage struct {
	id           uuid.UUID
	title        string
	displayOrder int32
	presentation []byte
	blocks       []normalizedBlock
}

type normalizedBlock struct {
	id           uuid.UUID
	pageID       uuid.UUID
	resourceID   uuid.UUID
	blockType    string
	required     bool
	displayOrder int32
}

// validateAndNormalize applies every payload-only save rule (§5-C/§5-D): limits,
// UUID uniqueness within the snapshot, node template order/cardinality, the
// resource-block↔node correspondence, and preceding-page answer references. It
// computes the preset columns from the current header (tri-state presetId).
// Resource existence (FK) is checked later against the DB.
func validateAndNormalize(doc documentInput, header Course) (normalizedDoc, error) {
	var out normalizedDoc

	if doc.SchemaVersion != 2 {
		return out, fmt.Errorf("%w: schemaVersion must be 2", ErrInvalidInput)
	}
	if l := len(doc.Code); l < 1 || l > 100 {
		return out, fmt.Errorf("%w: code length out of range", ErrInvalidInput)
	}
	if l := len(doc.Title); l < 1 || l > 200 {
		return out, fmt.Errorf("%w: title length out of range", ErrInvalidInput)
	}
	if doc.Description != nil && len(*doc.Description) > 4000 {
		return out, fmt.Errorf("%w: description too long", ErrInvalidInput)
	}
	if len(doc.Presentation) == 0 {
		return out, fmt.Errorf("%w: course presentation required", ErrInvalidPresentation)
	}
	if len(doc.Pages) > maxPages {
		return out, fmt.Errorf("%w: too many pages", ErrDocumentTooLarge)
	}

	selection, presetID, presetChanged, err := resolvePreset(doc.PresetID, header)
	if err != nil {
		return out, err
	}

	// Snapshot-wide uniqueness: page ids, block ids and node ids must all be
	// distinct from one another (no cross-page reuse, blockId != nodeId).
	// Cross-save deleted-id reuse is a separate tombstone concern, deferred.
	seenID := map[uuid.UUID]struct{}{}
	claim := func(id uuid.UUID, what string) error {
		if id == uuid.Nil {
			return fmt.Errorf("%w: %s has nil id", ErrInvalidInput, what)
		}
		if _, dup := seenID[id]; dup {
			return fmt.Errorf("%w: duplicate id %s (%s)", ErrInvalidInput, id, what)
		}
		seenID[id] = struct{}{}
		return nil
	}

	// First pass: register page and block ids and build a page-index lookup so
	// answer references can be checked against preceding pages.
	pageIndex := map[uuid.UUID]int{}
	questionBlocksByPage := map[uuid.UUID]map[uuid.UUID]struct{}{}
	for i, pg := range doc.Pages {
		if err := claim(pg.ID, "page"); err != nil {
			return out, err
		}
		pageIndex[pg.ID] = i
		qbs := map[uuid.UUID]struct{}{}
		for _, b := range pg.Blocks {
			if b.Type == "QUESTION" {
				qbs[b.ID] = struct{}{}
			}
		}
		questionBlocksByPage[pg.ID] = qbs
	}

	pages := make([]normalizedPage, 0, len(doc.Pages))
	for i, pg := range doc.Pages {
		np, err := normalizePage(pg, int32(i), seenID, claim, pageIndex, questionBlocksByPage, &out)
		if err != nil {
			return out, err
		}
		pages = append(pages, np)
	}

	out.code = doc.Code
	out.title = doc.Title
	out.description = doc.Description
	out.presentation = doc.Presentation
	out.presetSelection = selection
	out.presetID = presetID
	out.presetChanged = presetChanged
	out.pages = pages
	return out, nil
}

func normalizePage(
	pg pageInput,
	order int32,
	seenID map[uuid.UUID]struct{},
	claim func(uuid.UUID, string) error,
	pageIndex map[uuid.UUID]int,
	questionBlocksByPage map[uuid.UUID]map[uuid.UUID]struct{},
	out *normalizedDoc,
) (normalizedPage, error) {
	var np normalizedPage
	if l := len(pg.Title); l < 1 || l > 200 {
		return np, fmt.Errorf("%w: page title length out of range", ErrInvalidInput)
	}
	if len(pg.Blocks) > maxBlocksPerPage {
		return np, fmt.Errorf("%w: too many blocks on page %s", ErrDocumentTooLarge, pg.ID)
	}

	// Blocks: register ids, classify, collect resource ids for the FK check.
	blocks := make([]normalizedBlock, 0, len(pg.Blocks))
	questionBlockOrder := make([]uuid.UUID, 0)
	resourceBlockIDs := map[uuid.UUID]string{} // block id -> type (TEXT/MEDIA/QUESTION)
	for j, b := range pg.Blocks {
		if err := claim(b.ID, "block"); err != nil {
			return np, err
		}
		if b.ResourceID == uuid.Nil {
			return np, fmt.Errorf("%w: block %s missing resourceId", ErrInvalidReference, b.ID)
		}
		switch b.Type {
		case "TEXT":
			out.textResourceIDs = append(out.textResourceIDs, b.ResourceID)
			resourceBlockIDs[b.ID] = "TEXT"
		case "MEDIA":
			out.mediaResource = append(out.mediaResource, b.ResourceID)
			resourceBlockIDs[b.ID] = "MEDIA"
		case "QUESTION":
			out.questionIDs = append(out.questionIDs, b.ResourceID)
			resourceBlockIDs[b.ID] = "QUESTION"
			questionBlockOrder = append(questionBlockOrder, b.ID)
		default:
			return np, fmt.Errorf("%w: block %s has unknown type %q", ErrInvalidInput, b.ID, b.Type)
		}
		blocks = append(blocks, normalizedBlock{
			id:           b.ID,
			pageID:       pg.ID,
			resourceID:   b.ResourceID,
			blockType:    b.Type,
			required:     b.Required,
			displayOrder: int32(j),
		})
	}

	// Presentation: structural validation of the node tree.
	if len(pg.Presentation) == 0 {
		return np, fmt.Errorf("%w: page %s presentation required", ErrInvalidPresentation, pg.ID)
	}
	var pres pagePresLite
	if err := json.Unmarshal(pg.Presentation, &pres); err != nil {
		return np, fmt.Errorf("%w: page %s presentation: %v", ErrInvalidPresentation, pg.ID, err)
	}
	if len(pres.ContextTextIDs) > maxContextTextIDs {
		return np, fmt.Errorf("%w: too many contextTextIds on page %s", ErrDocumentTooLarge, pg.ID)
	}
	out.textResourceIDs = append(out.textResourceIDs, pres.ContextTextIDs...)

	if err := validateNodeTemplate(pg, pres, seenID, claim, resourceBlockIDs, questionBlockOrder, pageIndex, questionBlocksByPage); err != nil {
		return np, err
	}

	np = normalizedPage{
		id:           pg.ID,
		title:        pg.Title,
		displayOrder: order,
		presentation: pg.Presentation,
		blocks:       blocks,
	}
	return np, nil
}

// validateNodeTemplate enforces the §5-A node rules: top-level order is exactly
// one reading-group, then at most one answer-reference, then question nodes;
// a row layout allows at most three questions; reading-group children carry at
// least one text node and no nested groups; every resource block maps 1:1 to a
// node and question-block order matches depth-first question-node order; answer
// references target a preceding page's QUESTION block.
func validateNodeTemplate(
	pg pageInput,
	pres pagePresLite,
	seenID map[uuid.UUID]struct{},
	claim func(uuid.UUID, string) error,
	resourceBlockIDs map[uuid.UUID]string,
	questionBlockOrder []uuid.UUID,
	pageIndex map[uuid.UUID]int,
	questionBlocksByPage map[uuid.UUID]map[uuid.UUID]struct{},
) error {
	totalNodes := countNodes(pres.Nodes)
	if totalNodes > maxNodesPerPage {
		return fmt.Errorf("%w: too many nodes on page %s", ErrDocumentTooLarge, pg.ID)
	}

	// Empty DRAFT page: no nodes and no blocks is allowed.
	if len(pres.Nodes) == 0 {
		if len(pg.Blocks) != 0 {
			return fmt.Errorf("%w: page %s has blocks but no nodes", ErrInvalidTemplate, pg.ID)
		}
		return nil
	}

	resourceNodeSeen := map[uuid.UUID]struct{}{}
	questionNodeOrder := make([]uuid.UUID, 0, len(questionBlockOrder))

	// registerBlockNode binds a node's blockId to a resource block of the
	// expected type, exactly once.
	registerBlockNode := func(nodeID *uuid.UUID, want string) error {
		if nodeID == nil {
			return fmt.Errorf("%w: %s node missing blockId on page %s", ErrInvalidTemplate, want, pg.ID)
		}
		got, ok := resourceBlockIDs[*nodeID]
		if !ok {
			return fmt.Errorf("%w: node references unknown block %s on page %s", ErrInvalidReference, *nodeID, pg.ID)
		}
		if got != want {
			return fmt.Errorf("%w: %s node points at %s block %s", ErrInvalidTemplate, want, got, *nodeID)
		}
		if _, dup := resourceNodeSeen[*nodeID]; dup {
			return fmt.Errorf("%w: block %s referenced by multiple nodes", ErrInvalidTemplate, *nodeID)
		}
		resourceNodeSeen[*nodeID] = struct{}{}
		return nil
	}

	sawReadingGroup := false
	sawAnswerRef := false
	questionCount := 0
	for idx, n := range pres.Nodes {
		switch n.Kind {
		case "reading-group":
			if idx != 0 {
				return fmt.Errorf("%w: reading-group must be the first node on page %s", ErrInvalidTemplate, pg.ID)
			}
			sawReadingGroup = true
			if err := validateReadingGroup(n, pg.ID, registerBlockNode); err != nil {
				return err
			}
		case "answer-reference":
			if !sawReadingGroup {
				return fmt.Errorf("%w: answer-reference before reading-group on page %s", ErrInvalidTemplate, pg.ID)
			}
			if sawAnswerRef {
				return fmt.Errorf("%w: more than one answer-reference on page %s", ErrInvalidTemplate, pg.ID)
			}
			if questionCount > 0 {
				return fmt.Errorf("%w: answer-reference after questions on page %s", ErrInvalidTemplate, pg.ID)
			}
			sawAnswerRef = true
			if err := validateAnswerReference(n, pg.ID, pageIndex, questionBlocksByPage); err != nil {
				return err
			}
		case "question":
			if !sawReadingGroup {
				return fmt.Errorf("%w: question before reading-group on page %s", ErrInvalidTemplate, pg.ID)
			}
			questionCount++
			if err := registerBlockNode(n.BlockID, "QUESTION"); err != nil {
				return err
			}
			questionNodeOrder = append(questionNodeOrder, *n.BlockID)
		default:
			return fmt.Errorf("%w: unexpected top-level node kind %q on page %s", ErrInvalidTemplate, n.Kind, pg.ID)
		}
	}

	if !sawReadingGroup {
		return fmt.Errorf("%w: page %s missing reading-group", ErrInvalidTemplate, pg.ID)
	}
	if pres.Layout.Questions == "row" && questionCount > maxQuestionsPerRow {
		return fmt.Errorf("%w: row layout allows at most %d questions on page %s", ErrInvalidTemplate, maxQuestionsPerRow, pg.ID)
	}

	// Every resource block must be matched by exactly one node.
	for id := range resourceBlockIDs {
		if _, ok := resourceNodeSeen[id]; !ok {
			return fmt.Errorf("%w: resource block %s has no matching node on page %s", ErrInvalidTemplate, id, pg.ID)
		}
	}
	// Question-block order must equal depth-first question-node order.
	if len(questionNodeOrder) != len(questionBlockOrder) {
		return fmt.Errorf("%w: question node/block count mismatch on page %s", ErrInvalidTemplate, pg.ID)
	}
	for i := range questionBlockOrder {
		if questionBlockOrder[i] != questionNodeOrder[i] {
			return fmt.Errorf("%w: question order mismatch on page %s", ErrInvalidTemplate, pg.ID)
		}
	}

	// Register node ids for snapshot-wide uniqueness (after structural checks so
	// template errors win over id errors).
	return claimNodeIDs(pres.Nodes, claim)
}

func validateReadingGroup(n pageNodeLite, pageID uuid.UUID, registerBlockNode func(*uuid.UUID, string) error) error {
	if len(n.Children) == 0 {
		return fmt.Errorf("%w: reading-group has no children on page %s", ErrInvalidTemplate, pageID)
	}
	sawText := false
	for _, c := range n.Children {
		switch c.Kind {
		case "text":
			sawText = true
			if err := registerBlockNode(c.BlockID, "TEXT"); err != nil {
				return err
			}
		case "image":
			if err := registerBlockNode(c.BlockID, "MEDIA"); err != nil {
				return err
			}
		case "simulation":
			// Simulation children carry no block; the simulation id whitelist is
			// enforced at publish time.
		default:
			return fmt.Errorf("%w: reading-group child kind %q not allowed on page %s", ErrInvalidTemplate, c.Kind, pageID)
		}
	}
	if !sawText {
		return fmt.Errorf("%w: reading-group needs at least one text child on page %s", ErrInvalidTemplate, pageID)
	}
	return nil
}

func validateAnswerReference(
	n pageNodeLite,
	pageID uuid.UUID,
	pageIndex map[uuid.UUID]int,
	questionBlocksByPage map[uuid.UUID]map[uuid.UUID]struct{},
) error {
	if len(n.References) == 0 {
		return fmt.Errorf("%w: answer-reference has no references on page %s", ErrInvalidTemplate, pageID)
	}
	cur := pageIndex[pageID]
	for _, ref := range n.References {
		target, ok := pageIndex[ref.PageID]
		if !ok {
			return fmt.Errorf("%w: answer-reference targets unknown page %s", ErrInvalidReference, ref.PageID)
		}
		if target >= cur {
			return fmt.Errorf("%w: answer-reference must target a preceding page (page %s)", ErrInvalidReference, pageID)
		}
		qbs := questionBlocksByPage[ref.PageID]
		if _, ok := qbs[ref.QuestionBlockID]; !ok {
			return fmt.Errorf("%w: answer-reference target %s is not a QUESTION block on page %s", ErrInvalidReference, ref.QuestionBlockID, ref.PageID)
		}
	}
	return nil
}

func countNodes(nodes []pageNodeLite) int {
	total := 0
	for _, n := range nodes {
		total++
		total += countNodes(n.Children)
	}
	return total
}

// claimNodeIDs registers every node id (including children) for snapshot-wide
// uniqueness. blockId is a reference to a block, not an id, so it is not claimed.
func claimNodeIDs(nodes []pageNodeLite, claim func(uuid.UUID, string) error) error {
	for _, n := range nodes {
		if err := claim(n.ID, "node"); err != nil {
			return err
		}
		if err := claimNodeIDs(n.Children, claim); err != nil {
			return err
		}
	}
	return nil
}

func resolvePreset(raw *json.RawMessage, header Course) (selection string, presetID *string, changed bool, err error) {
	if raw == nil {
		// Omitted: preserve the current selection (never a change).
		sel := header.PresetSelection
		if sel == "" {
			sel = "UNSELECTED"
		}
		if header.PresetID.Valid {
			id := header.PresetID.String
			return sel, &id, false, nil
		}
		return sel, nil, false, nil
	}
	trimmed := string(*raw)
	if trimmed == "null" {
		// Explicit clear: no catalog check needed.
		return "UNSELECTED", nil, false, nil
	}
	var id string
	if e := json.Unmarshal(*raw, &id); e != nil || id == "" {
		return "", nil, false, fmt.Errorf("%w: presetId must be a non-empty string or null", ErrInvalidInput)
	}
	// A first or changed selection must be verified against the catalog by the
	// service; an unchanged id does not re-trigger verification.
	unchanged := header.PresetSelection == "SELECTED" && header.PresetID.Valid && header.PresetID.String == id
	return "SELECTED", &id, !unchanged, nil
}
