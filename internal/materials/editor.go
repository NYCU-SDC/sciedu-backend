package materials

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// maxHydratedTextBytes caps the total TEXT resource payload returned by the
// editor read. Larger documents return 413 rather than truncating.
const maxHydratedTextBytes = 20 * 1024 * 1024

// mediaURLPrefix is the controlled read path for a media resource. Full media
// metadata (mimeType/sizeBytes/width/height/sha256) is not persisted yet; it is
// stubbed here and belongs to a later uploads task.
const mediaURLPrefix = "/api/content/media/"

// EditorDocument is the complete v2 course snapshot returned by GET editor.
// presentation and each page's presentation are passed through from stored
// JSONB; correct answers, submissions, chat and file bytes are excluded.
type EditorDocument struct {
	SchemaVersion     int             `json:"schemaVersion"`
	ID                uuid.UUID       `json:"id"`
	Revision          int64           `json:"revision"`
	Code              string          `json:"code"`
	Title             string          `json:"title"`
	Description       *string         `json:"description,omitempty"`
	Status            string          `json:"status"`
	Presentation      json.RawMessage `json:"presentation"`
	Preset            presetState     `json:"preset"`
	Pages             []editorPage    `json:"pages"`
	Resources         resources       `json:"resources"`
	Editable          bool            `json:"editable"`
	EditBlockedReason *string         `json:"editBlockedReason"`
	Warnings          []warning       `json:"warnings,omitempty"`
	CreatedAt         time.Time       `json:"createdAt"`
	UpdatedAt         time.Time       `json:"updatedAt"`
}

// warning is a non-fatal note attached to an editor document (e.g. a copy that
// deliberately dropped correct answers). Warnings never mean the op failed.
type warning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type presetState struct {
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

// mediaResource is a stub: only id/type/url are real. The remaining spec fields
// (mimeType/sizeBytes/width/height/sha256) are not persisted yet.
type mediaResource struct {
	ID   uuid.UUID `json:"id"`
	Type string    `json:"type"`
	URL  string    `json:"url"`
}

// documentParts is the raw material the store fetches; assembleDocument turns it
// into an EditorDocument. Keeping assembly pure makes it unit-testable.
type documentParts struct {
	header   Course
	pages    []ListPagesForDocumentRow
	blocks   []PageBlock
	contents []Content
	question []ListQuestionsByIDsRow
	options  []ListOptionsByQuestionIDsRow
}

// pagePresentationContext is the only field assembly reads out of a page's
// opaque presentation JSON: context TEXT ids must also be hydrated into
// resources.texts even though no block references them.
type pagePresentationContext struct {
	ContextTextIDs []uuid.UUID `json:"contextTextIds"`
}

// collectReferenceIDs gathers the content and question ids the store must
// hydrate: content/question blocks plus the context TEXT ids held in each page's
// presentation. Returned ids are deduplicated.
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
		// No v2 presentation: a legacy course. Projection is deferred, so the
		// editor cannot render it yet.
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
		// Context TEXT ids are hydrated as resources even without a block.
		if len(pg.Presentation) > 0 {
			var ctx pagePresentationContext
			if err := json.Unmarshal(pg.Presentation, &ctx); err == nil {
				for _, id := range ctx.ContextTextIDs {
					referencedText[id] = struct{}{}
				}
			}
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

	res, err := buildResources(contentByID, optionsByQuestion, p.question, referencedText, referencedMedia, referencedQuestion)
	if err != nil {
		return EditorDocument{}, err
	}

	editable, blockedReason := projectEditability(p.header)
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

// projectEditability derives the editor's editable flag and editBlockedReason
// from the authoritative course usage evidence owned by TE-03
// (courses.usage_state: NEVER_USED / USED / UNCONFIRMED), per the data-contract
// mapping:
//
//	NEVER_USED  -> editable=true,  reason=nil
//	USED        -> editable=false, reason="FORMALLY_USED"
//	UNCONFIRMED -> editable=false, reason="LEGACY_USAGE_UNCONFIRMED"
//
// That column is not in this schema yet (TE-03 owns its migration), so until it
// lands this projects NEVER_USED and the protection lock stays inert. The write
// side (who sets usage_state) is the experiment lifecycle, not this ticket.
func projectEditability(_ Course) (editable bool, blockedReason *string) {
	// TODO(TE-03): read courses.usage_state and map it here.
	return true, nil
}

func buildResources(
	contentByID map[uuid.UUID]Content,
	optionsByQuestion map[uuid.UUID][]questionOption,
	questionRows []ListQuestionsByIDsRow,
	referencedText, referencedMedia, referencedQuestion map[uuid.UUID]struct{},
) (resources, error) {
	var totalTextBytes int
	texts := make([]textResource, 0, len(referencedText))
	for id := range referencedText {
		content, ok := contentByID[id]
		if !ok {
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
		media = append(media, mediaResource{ID: id, Type: "MEDIA", URL: mediaURLPrefix + id.String()})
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
		opts := optionsByQuestion[id]
		if opts == nil {
			opts = []questionOption{}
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

func buildPresetState(selection string, presetID pgtype.Text) presetState {
	ps := presetState{Selection: selection}
	if selection == "SELECTED" && presetID.Valid {
		id := presetID.String
		ps.PresetID = &id
		// D6 stub: the SciLLM catalog is not wired yet, so availability is
		// reported optimistically. Real lookup lands with preset verification.
		avail := "AVAILABLE"
		ps.Availability = &avail
	}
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
