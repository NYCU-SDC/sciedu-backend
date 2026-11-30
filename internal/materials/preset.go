package materials

import "context"

// PresetCatalog validates preset ids against the SciLLM environment directory.
// Lookup reports whether the id is present (available) in the catalog; a non-nil
// error means the catalog could not be consulted and the selection is
// unverifiable.
type PresetCatalog interface {
	Lookup(ctx context.Context, presetID string) (available bool, err error)
}

// unreachablePresetCatalog is the default until the SciLLM catalog is wired. It
// reports every lookup as unverifiable, so a first or changed preset selection
// returns 503 rather than pretending verification passed.
type unreachablePresetCatalog struct{}

func (unreachablePresetCatalog) Lookup(context.Context, string) (bool, error) {
	return false, ErrPresetCatalogUnavailable
}

// checkPreset applies the catalog gate to a save's resolved preset. A first or
// changed SELECTED preset must verify (missing id -> 422, unreachable -> 503);
// an unchanged SELECTED preset is saved regardless, with a warning when it is
// removed or unverifiable.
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
