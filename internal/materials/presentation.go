package materials

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

type pageLayoutLiteV2 struct {
	Reading   string `json:"reading"`
	Questions string `json:"questions"`
}

func strictJSON(raw []byte, v any) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(v) == nil
}

func validChat(raw json.RawMessage, course bool) bool {
	if string(raw) == "null" {
		return true
	}
	var cfg struct {
		Greeting     *string
		Suggestions  []string
		Name         *string
		RatioPercent *int
	}
	if !strictJSON(raw, &cfg) || cfg.Greeting == nil || utf8.RuneCountInString(*cfg.Greeting) > 2000 || cfg.Suggestions == nil || len(cfg.Suggestions) > 3 {
		return false
	}
	if course {
		if cfg.RatioPercent == nil || *cfg.RatioPercent < 25 || *cfg.RatioPercent > 40 || cfg.Name == nil || *cfg.Name == "" || utf8.RuneCountInString(*cfg.Name) > 80 {
			return false
		}
	} else if cfg.Name != nil || cfg.RatioPercent != nil {
		return false
	}
	seen := map[string]bool{}
	for _, v := range cfg.Suggestions {
		v = strings.TrimSpace(v)
		if v == "" || utf8.RuneCountInString(v) > 200 || seen[v] {
			return false
		}
		seen[v] = true
	}
	return true
}

func validatePresentations(doc documentInput) error {
	var c struct {
		Version             int
		Profile, Navigation string
		ChatAppearance      json.RawMessage
	}
	if !strictJSON(doc.Presentation, &c) || c.Version != 2 || c.Navigation != "stepper" || !validChat(c.ChatAppearance, true) {
		return ErrInvalidPresentation
	}
	if _, ok := supportedProfiles[c.Profile]; !ok {
		return ErrInvalidPresentation
	}
	for _, pg := range doc.Pages {
		var p struct {
			Version                                int
			Stage, MentalSet, Notice, ChatOverride json.RawMessage
			ChatEnabled                            *bool
			Preview                                bool
			PreviewLabel                           string
			Layout                                 pageLayoutLiteV2
			ContextTextIDs                         []string
			Nodes                                  []json.RawMessage
		}
		if !strictJSON(pg.Presentation, &p) || p.Version != 2 || p.ChatEnabled == nil || p.ContextTextIDs == nil || p.Nodes == nil || !validChat(p.ChatOverride, false) || utf8.RuneCountInString(p.PreviewLabel) > 200 {
			return ErrInvalidPresentation
		}
		if (p.Layout.Reading != "stacked" && p.Layout.Reading != "split") || (p.Layout.Questions != "column" && p.Layout.Questions != "row") {
			return ErrInvalidPresentation
		}
		switch string(p.Stage) {
		case "null", `"initial"`, `"argumentation"`, `"simulation"`, `"final"`, `"ccm-initial"`, `"ccm-observation"`, `"ccm-discussion"`, `"ccm-final"`:
		default:
			return ErrInvalidPresentation
		}
		if (string(p.MentalSet) != "null" && string(p.MentalSet) != "1" && string(p.MentalSet) != "2") || (string(p.Notice) != "null" && string(p.Notice) != `"ccm-linear-test"`) {
			return ErrInvalidPresentation
		}
		for _, node := range p.Nodes {
			if err := validateNodeFields(node, p.Preview, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// Template ordering and UUID ownership are checked separately in normalizePage.
func validateNodeFields(raw json.RawMessage, preview, child bool) error {
	var tag struct{ Kind string }
	if json.Unmarshal(raw, &tag) != nil {
		return ErrInvalidTemplate
	}
	type base struct{ ID, Kind string }
	switch tag.Kind {
	case "reading-group":
		var n struct {
			base
			Children []json.RawMessage
		}
		if child || !strictJSON(raw, &n) || len(n.Children) == 0 {
			return ErrInvalidTemplate
		}
		for _, c := range n.Children {
			if err := validateNodeFields(c, preview, true); err != nil {
				return err
			}
		}
	case "text":
		var n struct {
			base
			BlockID, Format string
		}
		if !child || !strictJSON(raw, &n) || n.Format != "markdown" {
			return ErrInvalidTemplate
		}
	case "image":
		var n struct {
			base
			BlockID      string
			Alt, Caption *string
		}
		if !child || !strictJSON(raw, &n) || n.Alt == nil || n.Caption == nil || utf8.RuneCountInString(*n.Alt) > 500 || utf8.RuneCountInString(*n.Caption) > 2000 {
			return ErrInvalidTemplate
		}
	case "simulation":
		var n struct {
			base
			SimulationID string
		}
		if preview || !child || !strictJSON(raw, &n) {
			return ErrInvalidTemplate
		}
		if _, ok := supportedSimulations[n.SimulationID]; !ok {
			return ErrInvalidReference
		}
	case "question":
		var n struct {
			base
			BlockID string
			Label   *string
			Input   questionInput
		}
		if child || !strictJSON(raw, &n) || n.Label == nil || utf8.RuneCountInString(*n.Label) > 200 {
			return ErrInvalidTemplate
		}
	case "answer-reference":
		var n struct {
			base
			Title      *string
			Display    string
			References []struct {
				PageID, QuestionBlockID string
				Label                   *string
			}
		}
		if child || !strictJSON(raw, &n) || n.Title == nil || utf8.RuneCountInString(*n.Title) > 200 || len(n.References) < 1 || len(n.References) > 12 || (n.Display != "table" && (n.Display != "single" || len(n.References) != 1)) {
			return ErrInvalidReference
		}
		for _, r := range n.References {
			if r.Label == nil || utf8.RuneCountInString(*r.Label) > 200 {
				return ErrInvalidReference
			}
		}
	default:
		return ErrInvalidTemplate
	}
	return nil
}
