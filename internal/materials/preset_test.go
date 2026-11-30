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
		w, err := serviceWithCatalog(fakeCatalog{available: true}).checkPreset(ctx, presetDoc("SELECTED", "p", true))
		require.NoError(t, err)
		assert.Empty(t, w)
	})
	t.Run("missing returns 422", func(t *testing.T) {
		_, err := serviceWithCatalog(fakeCatalog{available: false}).checkPreset(ctx, presetDoc("SELECTED", "p", true))
		assert.ErrorIs(t, err, ErrPresetNotAvailable)
	})
	t.Run("unreachable returns 503", func(t *testing.T) {
		_, err := serviceWithCatalog(fakeCatalog{err: errors.New("down")}).checkPreset(ctx, presetDoc("SELECTED", "p", true))
		assert.ErrorIs(t, err, ErrPresetCatalogUnavailable)
	})
}

func TestCheckPresetUnchanged(t *testing.T) {
	ctx := context.Background()

	t.Run("available: no warning", func(t *testing.T) {
		w, err := serviceWithCatalog(fakeCatalog{available: true}).checkPreset(ctx, presetDoc("SELECTED", "p", false))
		require.NoError(t, err)
		assert.Empty(t, w)
	})
	t.Run("removed: warning, still saved", func(t *testing.T) {
		w, err := serviceWithCatalog(fakeCatalog{available: false}).checkPreset(ctx, presetDoc("SELECTED", "p", false))
		require.NoError(t, err)
		require.Len(t, w, 1)
		assert.Equal(t, "PRESET_REMOVED", w[0].Code)
	})
	t.Run("unreachable: warning, still saved", func(t *testing.T) {
		w, err := serviceWithCatalog(fakeCatalog{err: errors.New("down")}).checkPreset(ctx, presetDoc("SELECTED", "p", false))
		require.NoError(t, err)
		require.Len(t, w, 1)
		assert.Equal(t, "PRESET_AVAILABILITY_UNKNOWN", w[0].Code)
	})
}

func TestCheckPresetNonSelectedSkipsCatalog(t *testing.T) {
	// A catalog that would error must not be consulted for UNSELECTED.
	w, err := serviceWithCatalog(fakeCatalog{err: errors.New("boom")}).checkPreset(context.Background(), presetDoc("UNSELECTED", "", false))
	require.NoError(t, err)
	assert.Empty(t, w)
}

func TestDefaultCatalogIsUnreachable(t *testing.T) {
	// The production default blocks a changed selection with 503.
	_, err := NewService(nil, nil).checkPreset(context.Background(), presetDoc("SELECTED", "p", true))
	assert.ErrorIs(t, err, ErrPresetCatalogUnavailable)
}
