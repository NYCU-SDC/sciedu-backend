package materials

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type fakeCatalog struct {
	available bool
	err       error
}

func (f fakeCatalog) Lookup(context.Context, string) (bool, error) { return f.available, f.err }

func presetDoc(selection, id string, changed bool) normalizedDoc {
	d := normalizedDoc{presetSelection: selection, presetChanged: changed}
	if id != "" {
		d.presetID = &id
	}
	return d
}

func serviceWithCatalog(c PresetCatalog) *Service {
	return &Service{catalog: c, logger: zap.NewNop()}
}

func TestCheckPresetChanged(t *testing.T) {
	ctx := context.Background()

	t.Run("available is accepted", func(t *testing.T) {
		_, w, err := serviceWithCatalog(fakeCatalog{available: true}).checkPreset(ctx, presetDoc("SELECTED", "p", true))
		require.NoError(t, err)
		assert.Empty(t, w)
	})
	t.Run("missing returns 422", func(t *testing.T) {
		_, _, err := serviceWithCatalog(fakeCatalog{available: false}).checkPreset(ctx, presetDoc("SELECTED", "p", true))
		assert.ErrorIs(t, err, ErrPresetNotAvailable)
	})
	t.Run("unreachable returns 503", func(t *testing.T) {
		_, _, err := serviceWithCatalog(fakeCatalog{err: errors.New("down")}).checkPreset(ctx, presetDoc("SELECTED", "p", true))
		assert.ErrorIs(t, err, ErrPresetCatalogUnavailable)
	})
}

func TestCheckPresetUnchanged(t *testing.T) {
	ctx := context.Background()

	t.Run("available: no warning", func(t *testing.T) {
		_, w, err := serviceWithCatalog(fakeCatalog{available: true}).checkPreset(ctx, presetDoc("SELECTED", "p", false))
		require.NoError(t, err)
		assert.Empty(t, w)
	})
	t.Run("removed: warning, still saved", func(t *testing.T) {
		_, w, err := serviceWithCatalog(fakeCatalog{available: false}).checkPreset(ctx, presetDoc("SELECTED", "p", false))
		require.NoError(t, err)
		require.Len(t, w, 1)
		assert.Equal(t, "PRESET_REMOVED", w[0].Code)
	})
	t.Run("unreachable: warning, still saved", func(t *testing.T) {
		_, w, err := serviceWithCatalog(fakeCatalog{err: errors.New("down")}).checkPreset(ctx, presetDoc("SELECTED", "p", false))
		require.NoError(t, err)
		require.Len(t, w, 1)
		assert.Equal(t, "PRESET_AVAILABILITY_UNKNOWN", w[0].Code)
	})
}

func TestCheckPresetNonSelectedSkipsCatalog(t *testing.T) {
	// A catalog that would error must not be consulted for UNSELECTED.
	_, w, err := serviceWithCatalog(fakeCatalog{err: errors.New("boom")}).checkPreset(context.Background(), presetDoc("UNSELECTED", "", false))
	require.NoError(t, err)
	assert.Empty(t, w)
}

func TestApplyPresetAvailability(t *testing.T) {
	ctx := context.Background()
	id := "preset-x"

	selected := func() *EditorDocument {
		return &EditorDocument{Preset: PresetState{Selection: "SELECTED", PresetID: &id}}
	}

	t.Run("available", func(t *testing.T) {
		d := selected()
		serviceWithCatalog(fakeCatalog{available: true}).applyPresetAvailability(ctx, d)
		require.NotNil(t, d.Preset.Availability)
		assert.Equal(t, "AVAILABLE", *d.Preset.Availability)
	})
	t.Run("removed", func(t *testing.T) {
		d := selected()
		serviceWithCatalog(fakeCatalog{available: false}).applyPresetAvailability(ctx, d)
		require.NotNil(t, d.Preset.Availability)
		assert.Equal(t, "REMOVED", *d.Preset.Availability)
	})
	t.Run("unreachable is UNKNOWN", func(t *testing.T) {
		d := selected()
		serviceWithCatalog(fakeCatalog{err: errors.New("down")}).applyPresetAvailability(ctx, d)
		require.NotNil(t, d.Preset.Availability)
		assert.Equal(t, "UNKNOWN", *d.Preset.Availability)
	})
	t.Run("unselected is untouched", func(t *testing.T) {
		d := &EditorDocument{Preset: PresetState{Selection: "UNSELECTED"}}
		serviceWithCatalog(fakeCatalog{available: true}).applyPresetAvailability(ctx, d)
		assert.Nil(t, d.Preset.Availability)
	})
}

func TestDefaultCatalogIsUnreachable(t *testing.T) {
	// The production default blocks a changed selection with 503.
	_, _, err := NewService(nil, nil).checkPreset(context.Background(), presetDoc("SELECTED", "p", true))
	assert.ErrorIs(t, err, ErrPresetCatalogUnavailable)
}
