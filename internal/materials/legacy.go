package materials

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// The original player reads configuration and hidden context from TEXT
// blocks 201 and 200. Only material pages reserve the latter position.
type legacyConfig struct {
	Version                 int
	Stage                   *string
	ChatEnabled             *bool
	Preview                 bool
	PreviewLabel            string
	MentalSet               *int
	Notice                  *string
	SimulationID            string
	TextChoices             map[string][]string
	PreviousAnswerPageIndex *int
	AnswerReferences        []struct {
		PageIndex, QuestionIndex int
		Label                    string
	}
}

type legacyNode map[string]any

func projectLegacy(p *documentParts) error {
	profile := "general"
	switch p.header.Code {
	case "scientific-argumentation-dark-room":
		profile = "sciarg"
	case "ccm-heart-and-blood", "ccm-heart-and-blood-v2":
		profile = "ccm"
	}
	p.header.Presentation = []byte(fmt.Sprintf(`{"version":2,"profile":%q,"navigation":"stepper","chatAppearance":null}`, profile))
	contents := map[uuid.UUID]Content{}
	for _, c := range p.contents {
		contents[c.ID] = c
	}
	kinds := map[uuid.UUID]string{}
	for _, q := range p.question {
		kinds[q.ID] = strings.ToLower(q.Type)
	}
	byPage := map[uuid.UUID][]PageBlock{}
	for _, b := range p.blocks {
		byPage[b.PageID] = append(byPage[b.PageID], b)
	}
	p.blocks = nil
	targets := make([][]uuid.UUID, len(p.pages))
	doc := documentInput{SchemaVersion: 2, Code: p.header.Code, Title: p.header.Title, Presentation: p.header.Presentation}
	for i, pg := range p.pages {
		if len(pg.Presentation) != 0 {
			return ErrUnsupportedVersion
		}
		cfg := legacyConfig{}
		blocks := byPage[pg.ID]
		for _, b := range blocks {
			c := contents[b.ContentID.Bytes]
			if c.Type == "TEXT" && b.DisplayOrder == 201 {
				d := json.NewDecoder(bytes.NewBufferString(c.Content))
				d.DisallowUnknownFields()
				if !json.Valid([]byte(c.Content)) || d.Decode(&cfg) != nil || cfg.Version != 1 || cfg.Stage == nil || cfg.ChatEnabled == nil {
					return ErrUnsupportedVersion
				}
			}
		}
		if profile == "ccm" && cfg.Version == 0 {
			return ErrUnsupportedVersion
		}
		reading, questions := "stacked", "column"
		if profile == "sciarg" {
			reading, questions = "split", "row"
		}
		page := pageInput{ID: pg.ID, Title: pg.Title}
		children := []legacyNode{}
		nodes := []legacyNode{}
		contextIDs := []uuid.UUID{}
		labels := map[int32]string{}
		for _, b := range blocks {
			c := contents[b.ContentID.Bytes]
			resource, kind := c.ID, c.Type
			node := legacyNode{"id": uuid.NewSHA1(b.ID, []byte("node")), "blockId": b.ID}
			switch {
			case b.QuestionID.Valid:
				resource, kind = b.QuestionID.Bytes, "QUESTION"
				label, ok := labels[b.DisplayOrder]
				if !ok {
					return ErrUnsupportedVersion
				}
				delete(labels, b.DisplayOrder)
				input := legacyNode{"kind": kinds[resource]}
				if opts, ok := cfg.TextChoices[strconv.Itoa(len(targets[i]))]; ok {
					if kinds[resource] != "text" {
						return ErrInvalidInputType
					}
					input = legacyNode{"kind": "text-choice", "options": opts}
					delete(cfg.TextChoices, strconv.Itoa(len(targets[i])))
				}
				node["kind"], node["label"], node["input"] = "question", label, input
				targets[i] = append(targets[i], b.ID)
				nodes = append(nodes, node)
			case c.Type == "TEXT" && b.DisplayOrder == 201:
				continue
			case c.Type == "TEXT" && b.DisplayOrder == 200 && (cfg.Version == 1 || profile != "general"):
				contextIDs = append(contextIDs, c.ID)
				continue
			case c.Type == "TEXT" && b.DisplayOrder >= 100 && b.DisplayOrder < 200 && b.DisplayOrder%10 == 0 && (cfg.Version == 1 || profile != "general"):
				labels[b.DisplayOrder+1] = c.Content
				continue
			case c.Type == "TEXT":
				if len(nodes) > 0 {
					return ErrUnsupportedVersion
				}
				node["kind"], node["format"] = "text", "markdown"
				children = append(children, node)
			case c.Type == "MEDIA":
				if len(nodes) > 0 {
					return ErrUnsupportedVersion
				}
				node["kind"], node["alt"], node["caption"] = "image", "", ""
				children = append(children, node)
			default:
				return ErrInvalidReference
			}
			b.DisplayOrder = int32(len(page.Blocks))
			p.blocks = append(p.blocks, b)
			page.Blocks = append(page.Blocks, blockInput{ID: b.ID, ResourceID: resource, Type: kind, Required: b.Required})
		}
		if len(labels) > 0 || len(cfg.TextChoices) > 0 {
			return ErrUnsupportedVersion
		}
		if cfg.SimulationID != "" {
			children = append(children, legacyNode{"kind": "simulation", "id": uuid.NewSHA1(pg.ID, []byte("simulation")), "simulationId": cfg.SimulationID})
		}
		refs, err := cfg.references(i, p.pages, targets)
		if err != nil {
			return err
		}
		if len(refs) > 0 {
			display := "table"
			if cfg.PreviousAnswerPageIndex != nil && len(refs) == 1 {
				display = "single"
			}
			nodes = append([]legacyNode{{"kind": "answer-reference", "id": uuid.NewSHA1(pg.ID, []byte("references")), "display": display, "title": "", "references": refs}}, nodes...)
		}
		if len(children) > 0 {
			nodes = append([]legacyNode{{"kind": "reading-group", "id": uuid.NewSHA1(pg.ID, []byte("reading")), "children": children}}, nodes...)
		}
		if len(nodes) == 0 && p.header.Status != CourseStatusDRAFT {
			return ErrUnsupportedVersion
		}
		page.Presentation, err = json.Marshal(legacyNode{"version": 2, "layout": pageLayoutLiteV2{reading, questions}, "nodes": nodes, "stage": cfg.Stage, "mentalSet": cfg.MentalSet, "notice": cfg.Notice, "preview": cfg.Preview, "previewLabel": cfg.PreviewLabel, "chatOverride": nil, "chatEnabled": cfg.ChatEnabled != nil && *cfg.ChatEnabled, "contextTextIds": contextIDs})
		if err != nil {
			return err
		}
		p.pages[i].Presentation = page.Presentation
		doc.Pages = append(doc.Pages, page)
	}
	if err := validatePresentations(doc); err != nil {
		return err
	}
	_, err := validateAndNormalize(doc, p.header)
	return err
}

func (c legacyConfig) references(index int, pages []ListPagesForDocumentRow, targets [][]uuid.UUID) ([]legacyNode, error) {
	refs := []legacyNode{}
	if c.PreviousAnswerPageIndex != nil {
		j := *c.PreviousAnswerPageIndex
		if j < 0 || j >= index || len(targets[j]) != 1 || len(c.AnswerReferences) > 0 {
			return nil, ErrUnsupportedVersion
		}
		refs = append(refs, legacyNode{"pageId": pages[j].ID, "questionBlockId": targets[j][0], "label": ""})
	}
	for _, r := range c.AnswerReferences {
		j, k := r.PageIndex, r.QuestionIndex
		if j < 0 || j >= index || k < 0 || k >= len(targets[j]) {
			return nil, ErrInvalidReference
		}
		refs = append(refs, legacyNode{"pageId": pages[j].ID, "questionBlockId": targets[j][k], "label": r.Label})
	}
	return refs, nil
}
