package materials

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// Hydrated TEXT over this limit returns 413 rather than truncating.
const maxHydratedTextBytes = 20 * 1024 * 1024

const mediaURLPrefix = "/api/content/media/"

type EditorDocument struct {
	SchemaVersion     int             `json:"schemaVersion"`
	ID                uuid.UUID       `json:"id"`
	Revision          int64           `json:"revision"`
	Code              string          `json:"code"`
	Title             string          `json:"title"`
	Description       *string         `json:"description,omitempty"`
	Status            string          `json:"status"`
	Presentation      json.RawMessage `json:"presentation"`
	Preset            PresetState     `json:"preset"`
	Pages             []editorPage    `json:"pages"`
	Resources         resources       `json:"resources"`
	Editable          bool            `json:"editable"`
	EditBlockedReason *string         `json:"editBlockedReason"`
	Warnings          []warning       `json:"warnings,omitempty"`
	CreatedAt         time.Time       `json:"createdAt"`
	UpdatedAt         time.Time       `json:"updatedAt"`
}

type warning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type PresetState struct {
	Selection    string  `json:"selection"`
	PresetID     *string `json:"presetId"`
	Availability *string `json:"availability"`
}

type editorPage struct {
	ID           uuid.UUID       `json:"id"`
	Title        string          `json:"title"`
	DisplayOrder int32           `json:"displayOrder"`
	Blocks       []editorBlock   `json:"blocks"`
	Presentation json.RawMessage `json:"presentation"`
	CreatedAt    time.Time       `json:"createdAt"`
	UpdatedAt    time.Time       `json:"updatedAt"`
}

type editorBlock struct {
	ID           uuid.UUID `json:"id"`
	PageID       uuid.UUID `json:"pageId"`
	Type         string    `json:"type"`
	ResourceID   uuid.UUID `json:"resourceId"`
	Required     bool      `json:"required"`
	DisplayOrder int32     `json:"displayOrder"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

type resources struct {
	Texts     []textResource     `json:"texts"`
	Questions []questionResource `json:"questions"`
	Media     []mediaResource    `json:"media"`
}

type textResource struct {
	ID      uuid.UUID `json:"id"`
	Type    string    `json:"type"`
	Content string    `json:"content"`
}

type questionResource struct {
	ID      uuid.UUID        `json:"id"`
	Type    string           `json:"type"`
	Content string           `json:"content"`
	Options []questionOption `json:"options"`
}

type questionOption struct {
	ID      uuid.UUID `json:"id"`
	Content string    `json:"content"`
	Label   string    `json:"label"`
}

type mediaResource struct {
	MIMEType  string    `json:"mimeType"`
	SizeBytes int64     `json:"sizeBytes"`
	Width     int32     `json:"width,omitempty"`
	Height    int32     `json:"height,omitempty"`
	SHA256    string    `json:"sha256,omitempty"`
	ID        uuid.UUID `json:"id"`
	Type      string    `json:"type"`
	URL       string    `json:"url"`
}

type documentParts struct {
	usage    string
	media    map[uuid.UUID]mediaResource
	header   Course
	pages    []ListPagesForDocumentRow
	blocks   []PageBlock
	contents []Content
	question []ListQuestionsByIDsRow
	options  []ListOptionsByQuestionIDsRow
}

// contextTextIds must be hydrated even though no block references them.
type pagePresentationContext struct {
	ContextTextIDs []uuid.UUID `json:"contextTextIds"`
}

func collectReferenceIDs(pages []ListPagesForDocumentRow, blocks []PageBlock) (contentIDs, questionIDs []uuid.UUID) {
	contentSet := map[uuid.UUID]struct{}{}
	questionSet := map[uuid.UUID]struct{}{}
	for _, b := range blocks {
		if b.ContentID.Valid {
			contentSet[uuid.UUID(b.ContentID.Bytes)] = struct{}{}
		}
		if b.QuestionID.Valid {
			questionSet[uuid.UUID(b.QuestionID.Bytes)] = struct{}{}
		}
	}
	for _, pg := range pages {
		if len(pg.Presentation) == 0 {
			continue
		}
		var ctx pagePresentationContext
		if err := json.Unmarshal(pg.Presentation, &ctx); err != nil {
			continue
		}
		for _, id := range ctx.ContextTextIDs {
			contentSet[id] = struct{}{}
		}
	}
	for id := range contentSet {
		contentIDs = append(contentIDs, id)
	}
	for id := range questionSet {
		questionIDs = append(questionIDs, id)
	}
	return contentIDs, questionIDs
}

func assembleDocument(p documentParts) (EditorDocument, error) {
	if len(p.header.Presentation) == 0 {
		// Only assembled v2 snapshots reach this layer.
		return EditorDocument{}, ErrUnsupportedVersion
	}

	contentByID := make(map[uuid.UUID]Content, len(p.contents))
	for _, c := range p.contents {
		contentByID[c.ID] = c
	}
	optionsByQuestion := make(map[uuid.UUID][]questionOption)
	for _, o := range p.options {
		optionsByQuestion[o.QuestionID] = append(optionsByQuestion[o.QuestionID], questionOption{
			ID:      o.ID,
			Content: o.Content,
			Label:   o.Label,
		})
	}

	blocksByPage := make(map[uuid.UUID][]editorBlock)
	referencedText := map[uuid.UUID]struct{}{}
	referencedMedia := map[uuid.UUID]struct{}{}
	referencedQuestion := map[uuid.UUID]struct{}{}

	for _, b := range p.blocks {
		block := editorBlock{
			ID:           b.ID,
			PageID:       b.PageID,
			Required:     b.Required,
			DisplayOrder: b.DisplayOrder,
			CreatedAt:    b.CreatedAt.Time,
			UpdatedAt:    b.UpdatedAt.Time,
		}
		switch {
		case b.ContentID.Valid:
			id := b.ContentID.Bytes
			resourceID := uuid.UUID(id)
			content, ok := contentByID[resourceID]
			if !ok {
				return EditorDocument{}, fmt.Errorf("%w: block %s references missing content %s", ErrInvalidReference, b.ID, resourceID)
			}
			block.Type = content.Type
			block.ResourceID = resourceID
			if content.Type == "MEDIA" {
				referencedMedia[resourceID] = struct{}{}
			} else {
				referencedText[resourceID] = struct{}{}
			}
		case b.QuestionID.Valid:
			resourceID := uuid.UUID(b.QuestionID.Bytes)
			block.Type = "QUESTION"
			block.ResourceID = resourceID
			referencedQuestion[resourceID] = struct{}{}
		default:
			return EditorDocument{}, fmt.Errorf("%w: block %s has neither content nor question", ErrInvalidReference, b.ID)
		}
		blocksByPage[b.PageID] = append(blocksByPage[b.PageID], block)
	}

	pages := make([]editorPage, 0, len(p.pages))
	for _, pg := range p.pages {
		if len(pg.Presentation) > 0 {
			var ctx pagePresentationContext
			if err := json.Unmarshal(pg.Presentation, &ctx); err == nil {
				for _, id := range ctx.ContextTextIDs {
					referencedText[id] = struct{}{}
				}
			}
		}
		if blocksByPage[pg.ID] == nil {
			blocksByPage[pg.ID] = []editorBlock{}
		}
		pages = append(pages, editorPage{
			ID:           pg.ID,
			Title:        pg.Title,
			DisplayOrder: pg.DisplayOrder,
			Blocks:       blocksByPage[pg.ID],
			Presentation: rawOrNull(pg.Presentation),
			CreatedAt:    pg.CreatedAt.Time,
			UpdatedAt:    pg.UpdatedAt.Time,
		})
	}

	res, err := buildResources(p.media, contentByID, optionsByQuestion, p.question, referencedText, referencedMedia, referencedQuestion)
	if err != nil {
		return EditorDocument{}, err
	}

	editable, blockedReason := ProjectEditability(p.usage)
	doc := EditorDocument{
		SchemaVersion:     2,
		ID:                p.header.ID,
		Revision:          p.header.Revision,
		Code:              p.header.Code,
		Title:             p.header.Title,
		Status:            string(p.header.Status),
		Presentation:      rawOrNull(p.header.Presentation),
		Preset:            buildPresetState(p.header.PresetSelection, p.header.PresetID),
		Pages:             pages,
		Resources:         res,
		Editable:          editable,
		EditBlockedReason: blockedReason,
		CreatedAt:         p.header.CreatedAt.Time,
		UpdatedAt:         p.header.UpdatedAt.Time,
	}
	if p.header.Description.Valid {
		doc.Description = &p.header.Description.String
	}
	return doc, nil
}

func ProjectEditability(usage string) (bool, *string) {
	if usage == "NEVER_USED" {
		return true, nil
	}
	reason := "LEGACY_USAGE_UNCONFIRMED"
	if usage == "USED" {
		reason = "FORMALLY_USED"
	}
	return false, &reason
}

func buildResources(
	metadata map[uuid.UUID]mediaResource,
	contentByID map[uuid.UUID]Content,
	optionsByQuestion map[uuid.UUID][]questionOption,
	questionRows []ListQuestionsByIDsRow,
	referencedText, referencedMedia, referencedQuestion map[uuid.UUID]struct{},
) (resources, error) {
	var totalTextBytes int
	texts := make([]textResource, 0, len(referencedText))
	for id := range referencedText {
		content, ok := contentByID[id]
		if !ok || content.Type != "TEXT" {
			return resources{}, fmt.Errorf("%w: missing text content %s", ErrInvalidReference, id)
		}
		totalTextBytes += len(content.Content)
		if totalTextBytes > maxHydratedTextBytes {
			return resources{}, ErrDocumentTooLarge
		}
		texts = append(texts, textResource{ID: id, Type: "TEXT", Content: content.Content})
	}

	media := make([]mediaResource, 0, len(referencedMedia))
	for id := range referencedMedia {
		item, ok := metadata[id]
		if !ok {
			return resources{}, fmt.Errorf("%w: missing media metadata %s", ErrInvalidReference, id)
		}
		item.ID, item.Type, item.URL = id, "MEDIA", mediaURLPrefix+id.String()
		media = append(media, item)
	}

	questionByID := make(map[uuid.UUID]ListQuestionsByIDsRow, len(questionRows))
	for _, q := range questionRows {
		questionByID[q.ID] = q
	}
	questions := make([]questionResource, 0, len(referencedQuestion))
	for id := range referencedQuestion {
		q, ok := questionByID[id]
		if !ok {
			return resources{}, fmt.Errorf("%w: missing question %s", ErrInvalidReference, id)
		}
		opts := []questionOption{}
		if q.Type == "CHOICE" {
			opts = append(opts, optionsByQuestion[id]...)
		}
		totalTextBytes += len(q.Content)
		for _, opt := range opts {
			totalTextBytes += len(opt.Content) + len(opt.Label)
		}
		if totalTextBytes > maxHydratedTextBytes {
			return resources{}, ErrDocumentTooLarge
		}
		questions = append(questions, questionResource{
			ID:      id,
			Type:    q.Type,
			Content: q.Content,
			Options: opts,
		})
	}

	sortResources(texts, questions, media)
	return resources{Texts: texts, Questions: questions, Media: media}, nil
}

func buildPresetState(selection string, presetID pgtype.Text) PresetState {
	ps := PresetState{Selection: selection}
	if selection == "SELECTED" && presetID.Valid {
		id := presetID.String
		ps.PresetID = &id
	}
	// Availability is computed by the service against the catalog, not here.
	return ps
}

func sortResources(texts []textResource, questions []questionResource, media []mediaResource) {
	sort.Slice(texts, func(i, j int) bool { return texts[i].ID.String() < texts[j].ID.String() })
	sort.Slice(questions, func(i, j int) bool { return questions[i].ID.String() < questions[j].ID.String() })
	sort.Slice(media, func(i, j int) bool { return media[i].ID.String() < media[j].ID.String() })
}

func rawOrNull(b []byte) json.RawMessage {
	if len(b) == 0 {
		return json.RawMessage("null")
	}
	return json.RawMessage(b)
}

// Recheck documents written by older deployments before publishing or copying.
// Hydration alone does not establish that every node targets the right block.
func validateStoredDocument(parts documentParts) error {
	editor, err := assembleDocument(parts)
	if err != nil {
		return err
	}
	in := documentInput{SchemaVersion: 2, Code: editor.Code, Title: editor.Title, Description: editor.Description, Presentation: editor.Presentation}
	for _, pg := range editor.Pages {
		page := pageInput{ID: pg.ID, Title: pg.Title, Presentation: pg.Presentation}
		for _, b := range pg.Blocks {
			page.Blocks = append(page.Blocks, blockInput{ID: b.ID, Type: b.Type, ResourceID: b.ResourceID, Required: b.Required})
		}
		in.Pages = append(in.Pages, page)
	}
	if err := validatePresentations(in); err != nil {
		return err
	}
	normalized, err := validateAndNormalize(in, parts.header)
	if err != nil {
		return err
	}
	for _, q := range editor.Resources.Questions {
		if normalized.questionTypes[q.ID] != q.Type {
			return ErrInvalidInputType
		}
	}
	return nil
}
