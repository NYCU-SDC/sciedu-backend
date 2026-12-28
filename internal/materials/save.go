package materials

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Save document limits; oversize returns 413, malformed input returns 422.
const (
	maxDocumentBytes   = 5 * 1024 * 1024
	maxPages           = 500
	maxBlocksPerPage   = 1000
	maxNodesPerPage    = 1000
	maxContextTextIDs  = 100
	maxQuestionsPerRow = 3
)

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
	PresetID      optionalString  `json:"presetId"`
	Pages         []pageInput     `json:"pages"`
}

// optionalString distinguishes an absent JSON key, an explicit null, and a
// value. json calls UnmarshalJSON for null on a value field but not for an
// absent key, so present stays false only when the key is omitted.
type optionalString struct {
	present bool
	value   *string
}

func (o *optionalString) UnmarshalJSON(b []byte) error {
	o.present = true
	if string(b) == "null" {
		o.value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	o.value = &s
	return nil
}

type pageInput struct {
	ID           uuid.UUID       `json:"id"`
	Title        string          `json:"title"`
	Blocks       []blockInput    `json:"blocks"`
	Presentation json.RawMessage `json:"presentation"`
}

// Required is a mandatory boolean, including false for text and media.
func (b *blockInput) UnmarshalJSON(raw []byte) error {
	type fields blockInput
	var wire struct {
		*fields
		Required *bool `json:"required"`
	}
	wire.fields = (*fields)(b)
	if !strictJSON(raw, &wire) || wire.Required == nil {
		return ErrInvalidInput
	}
	b.Required = *wire.Required
	return nil
}

type blockInput struct {
	ID         uuid.UUID `json:"id"`
	ResourceID uuid.UUID `json:"resourceId"`
	Type       string    `json:"type"`
	Required   bool      `json:"required"`
}

// Structural view for template validation; the node tree is stored as opaque JSONB.
type questionInput struct {
	Kind    string   `json:"kind"`
	Options []string `json:"options"`
}

func (in questionInput) questionType() (string, error) {
	switch in.Kind {
	case "text", "choice":
		if in.Options != nil {
			return "", fmt.Errorf("%w: only text-choice accepts input options", ErrInvalidInputType)
		}
		if in.Kind == "choice" {
			return "CHOICE", nil
		}
		return "TEXT", nil
	case "text-choice":
		if len(in.Options) < 2 || len(in.Options) > 10 {
			return "", fmt.Errorf("%w: text-choice requires two to ten options", ErrInvalidInputType)
		}
		seen := make(map[string]bool, len(in.Options))
		for _, option := range in.Options {
			if option == "" || utf8.RuneCountInString(option) > 100 || seen[option] {
				return "", fmt.Errorf("%w: invalid or duplicate text-choice option", ErrInvalidInputType)
			}
			seen[option] = true
		}
		return "TEXT", nil
	default:
		return "", fmt.Errorf("%w: missing or unknown question input", ErrInvalidInputType)
	}
}

type pageNodeLite struct {
	Input        questionInput   `json:"input"`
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

type normalizedDoc struct {
	code            string
	title           string
	description     *string
	presentation    []byte
	presetSelection string
	presetID        *string
	presetChanged   bool // a SELECTED preset differing from the course's current one
	pages           []normalizedPage
	textResourceIDs []uuid.UUID
	mediaResource   []uuid.UUID
	questionTypes   map[uuid.UUID]string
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

// validateAndNormalize applies all payload-only save rules; resource existence
// (FK) is checked later against the DB.
func validateAndNormalize(doc documentInput, header Course) (normalizedDoc, error) {
	var out normalizedDoc

	if doc.SchemaVersion != 2 {
		return out, fmt.Errorf("%w: schemaVersion must be 2", ErrInvalidInput)
	}
	if l := utf8.RuneCountInString(doc.Code); l < 1 || l > 100 || strings.TrimSpace(doc.Code) == "" {
		return out, fmt.Errorf("%w: code length out of range", ErrInvalidInput)
	}
	if l := utf8.RuneCountInString(doc.Title); l < 1 || l > 200 || strings.TrimSpace(doc.Title) == "" {
		return out, fmt.Errorf("%w: title length out of range", ErrInvalidInput)
	}
	if doc.Description != nil && utf8.RuneCountInString(*doc.Description) > 4000 {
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

	// Snapshot-wide uniqueness: page/block/node ids all distinct (blockId != nodeId).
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

	// Index pages and question blocks so answer-refs can check preceding pages.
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
	if l := utf8.RuneCountInString(pg.Title); l < 1 || l > 200 || strings.TrimSpace(pg.Title) == "" {
		return np, fmt.Errorf("%w: page title length out of range", ErrInvalidInput)
	}
	if len(pg.Blocks) > maxBlocksPerPage {
		return np, fmt.Errorf("%w: too many blocks on page %s", ErrDocumentTooLarge, pg.ID)
	}

	blocks := make([]normalizedBlock, 0, len(pg.Blocks))
	questionResource := make(map[uuid.UUID]uuid.UUID)
	questionBlockOrder := make([]uuid.UUID, 0)
	resourceBlockIDs := map[uuid.UUID]string{} // block id -> type (TEXT/MEDIA/QUESTION)
	for j, b := range pg.Blocks {
		if err := claim(b.ID, "block"); err != nil {
			return np, err
		}
		if b.ResourceID == uuid.Nil {
			return np, fmt.Errorf("%w: block %s missing resourceId", ErrInvalidReference, b.ID)
		}
		if b.Required && (b.Type == "TEXT" || b.Type == "MEDIA") {
			return np, fmt.Errorf("%w: only question blocks can be required", ErrInvalidPresentation)
		}
		switch b.Type {
		case "TEXT":
			out.textResourceIDs = append(out.textResourceIDs, b.ResourceID)
			resourceBlockIDs[b.ID] = "TEXT"
		case "MEDIA":
			out.mediaResource = append(out.mediaResource, b.ResourceID)
			resourceBlockIDs[b.ID] = "MEDIA"
		case "QUESTION":
			questionResource[b.ID] = b.ResourceID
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
	if len(dedupeUUIDs(pres.ContextTextIDs)) != len(pres.ContextTextIDs) {
		return np, fmt.Errorf("%w: duplicate contextTextIds on page %s", ErrInvalidReference, pg.ID)
	}
	for _, b := range pg.Blocks {
		if b.Type == "TEXT" && slices.Contains(pres.ContextTextIDs, b.ResourceID) {
			return np, fmt.Errorf("%w: visible text cannot also be context-only on the same page", ErrInvalidReference)
		}
	}
	out.textResourceIDs = append(out.textResourceIDs, pres.ContextTextIDs...)

	if err := validateNodeTemplate(pg, pres, seenID, claim, resourceBlockIDs, questionBlockOrder, pageIndex, questionBlocksByPage); err != nil {
		return np, err
	}

	for _, node := range pres.Nodes {
		if node.Kind != "question" {
			continue
		}
		kind, err := node.Input.questionType()
		if err != nil {
			return np, err
		}
		id := questionResource[*node.BlockID]
		if out.questionTypes == nil {
			out.questionTypes = make(map[uuid.UUID]string)
		}
		if prior, ok := out.questionTypes[id]; ok && prior != kind {
			return np, fmt.Errorf("%w: incompatible inputs for question %s", ErrInvalidInputType, id)
		}
		out.questionTypes[id] = kind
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

// validateNodeTemplate enforces node order/cardinality, reading-group contents,
// the row three-question cap, block↔node 1:1, question order, and preceding-page
// answer references.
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

	for id := range resourceBlockIDs {
		if _, ok := resourceNodeSeen[id]; !ok {
			return fmt.Errorf("%w: resource block %s has no matching node on page %s", ErrInvalidTemplate, id, pg.ID)
		}
	}
	if len(questionNodeOrder) != len(questionBlockOrder) {
		return fmt.Errorf("%w: question node/block count mismatch on page %s", ErrInvalidTemplate, pg.ID)
	}
	for i := range questionBlockOrder {
		if questionBlockOrder[i] != questionNodeOrder[i] {
			return fmt.Errorf("%w: question order mismatch on page %s", ErrInvalidTemplate, pg.ID)
		}
	}

	// After structural checks so template errors win over id errors.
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
			// Simulation nodes have no backing block.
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

// claimNodeIDs registers every node id (incl. children); blockId is a reference, not an id.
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

func resolvePreset(p optionalString, header Course) (selection string, presetID *string, changed bool, err error) {
	if !p.present {
		// Omitted: preserve the current selection.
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
	if p.value == nil {
		// Explicit null: clear the selection.
		return "UNSELECTED", nil, false, nil
	}
	id := *p.value
	if id == "" {
		return "", nil, false, fmt.Errorf("%w: presetId must be a non-empty string or null", ErrInvalidInput)
	}
	// Only a first/changed selection is verified against the catalog downstream.
	unchanged := header.PresetSelection == "SELECTED" && header.PresetID.Valid && header.PresetID.String == id
	return "SELECTED", &id, !unchanged, nil
}

// A replay must be claimed before business validation. Only extract candidate
// IDs here. The locked save validates the document and resource access.
func pendingContentIDs(doc documentInput) []uuid.UUID {
	var ids []uuid.UUID
	for _, page := range doc.Pages {
		for _, b := range page.Blocks {
			if b.Type == "TEXT" || b.Type == "MEDIA" {
				ids = append(ids, b.ResourceID)
			}
		}
		var presentation pagePresentationContext
		if json.Unmarshal(page.Presentation, &presentation) == nil {
			ids = append(ids, presentation.ContextTextIDs...)
		}
	}
	return dedupeUUIDs(ids)
}
