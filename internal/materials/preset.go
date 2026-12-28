package materials

import "context"

// PresetCatalog validates preset ids; a non-nil error means the catalog is unreachable.
type PresetCatalog interface {
	Lookup(ctx context.Context, presetID string) (available bool, err error)
}

// Fail closed for new selections when a service has no catalog configured.
type unreachablePresetCatalog struct{}

func (unreachablePresetCatalog) Lookup(context.Context, string) (bool, error) {
	return false, ErrPresetCatalogUnavailable
}

// checkPreset gates a save's preset: a first/changed SELECTED must verify
// (missing -> 422, unreachable -> 503); an unchanged one saves with a warning
// when removed or unverifiable.
func (s *Service) checkPreset(ctx context.Context, doc normalizedDoc) (*string, []warning, error) {
	availability := s.presetAvailability(ctx, doc.presetSelection, doc.presetID)
	if availability != nil && doc.presetChanged {
		switch *availability {
		case "UNKNOWN":
			return nil, nil, ErrPresetCatalogUnavailable
		case "REMOVED":
			return nil, nil, ErrPresetNotAvailable
		}
	}
	return availability, presetWarnings(availability), nil
}

func presetWarnings(availability *string) []warning {
	if availability == nil {
		return nil
	}
	switch *availability {
	case "UNKNOWN":
		return []warning{{Code: "PRESET_AVAILABILITY_UNKNOWN", Message: "preset availability could not be verified"}}
	case "REMOVED":
		return []warning{{Code: "PRESET_REMOVED", Message: "the selected preset is no longer available"}}
	}
	return nil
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
