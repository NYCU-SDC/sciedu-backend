package materials

import "context"

// PresetCatalog validates preset ids; a non-nil error means the catalog is unreachable.
type PresetCatalog interface {
	Lookup(ctx context.Context, presetID string) (available bool, err error)
}

// unreachablePresetCatalog is the default until the SciLLM catalog is wired: it
// never verifies, so a first/changed preset returns 503 instead of pretending.
type unreachablePresetCatalog struct{}

func (unreachablePresetCatalog) Lookup(context.Context, string) (bool, error) {
	return false, ErrPresetCatalogUnavailable
}

// checkPreset gates a save's preset: a first/changed SELECTED must verify
// (missing -> 422, unreachable -> 503); an unchanged one saves with a warning
// when removed or unverifiable.
func (s *Service) checkPreset(ctx context.Context, doc normalizedDoc) ([]warning, error) {
	if doc.presetSelection != "SELECTED" || doc.presetID == nil {
		return nil, nil
	}

	available, err := s.catalog.Lookup(ctx, *doc.presetID)

	if doc.presetChanged {
		if err != nil {
			return nil, ErrPresetCatalogUnavailable
		}
		if !available {
			return nil, ErrPresetNotAvailable
		}
		return nil, nil
	}

	// Unchanged selection: never blocks the save.
	switch {
	case err != nil:
		return []warning{{Code: "PRESET_AVAILABILITY_UNKNOWN", Message: "preset availability could not be verified"}}, nil
	case !available:
		return []warning{{Code: "PRESET_REMOVED", Message: "the selected preset is no longer available"}}, nil
	default:
		return nil, nil
	}
}

type presetIDs func(context.Context) (map[string]bool, error)

func (f presetIDs) Lookup(ctx context.Context, id string) (bool, error) {
	ids, err := f(ctx)
	return ids[id], err
}

func (s *Service) WithPresetCatalog(fetch func(context.Context) (map[string]bool, error)) *Service {
	s.catalog = presetIDs(fetch)
	return s
}
