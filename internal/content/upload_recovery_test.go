package content

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

type recoveryTestDB struct {
	locks     []bool
	reference func(string, string) (bool, error)
}

type recoveryTestTx struct {
	pgx.Tx
	*recoveryTestDB
}

func (db *recoveryTestDB) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	return &recoveryTestTx{recoveryTestDB: db}, nil
}

func (tx *recoveryTestTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	return mediaTestRow(func(dest ...any) error {
		if len(tx.locks) != 0 {
			*dest[0].(*bool) = tx.locks[0]
			tx.locks = tx.locks[1:]
			return nil
		}
		referenced, err := tx.reference(args[0].(string), args[1].(string))
		*dest[0].(*bool) = referenced
		return err
	})
}

func (*recoveryTestTx) Commit(context.Context) error   { return nil }
func (*recoveryTestTx) Rollback(context.Context) error { return nil }

func TestInterruptedUploadRecovery(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tt := range []struct {
		name                    string
		age                     time.Duration
		lock, referenced        bool
		queryErr                error
		wantRemoved, wantMarker bool
	}{
		{"young", abandonedUploadAge - time.Second, false, false, nil, false, false},
		{"active writer", abandonedUploadAge, false, false, nil, false, false},
		{"uncertain database", abandonedUploadAge, true, false, errors.New("database unavailable"), false, false},
		{"committed without marker", abandonedUploadAge, true, true, nil, false, true},
		{"abandoned", abandonedUploadAge, true, false, nil, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, uploadDirectory, uuid.NewString())
			require.NoError(t, os.MkdirAll(dir, 0o700))
			content := filepath.Join(dir, "upload.png")
			require.NoError(t, os.WriteFile(content, []byte("sample"), 0o600))
			legacy := filepath.Join(root, "legacy.png")
			require.NoError(t, os.WriteFile(legacy, []byte("preserve"), 0o600))
			now := time.Now().Truncate(time.Second)
			marked := now.Add(-tt.age)
			require.NoError(t, os.Chtimes(dir, marked, marked))
			db := &recoveryTestDB{locks: []bool{tt.lock}, reference: func(prefix, absolutePrefix string) (bool, error) {
				require.Equal(t, toStoredPath(dir)+"/", prefix)
				require.Equal(t, prefix, absolutePrefix)
				return tt.referenced, tt.queryErr
			}}
			require.NoError(t, recoverUploads(t.Context(), db, root, now, NewService(nil, nil).logger))
			legacyBytes, err := os.ReadFile(legacy)
			require.NoError(t, err)
			require.Equal(t, "preserve", string(legacyBytes))
			if tt.wantRemoved {
				require.NoDirExists(t, dir)
			} else {
				require.FileExists(t, content)
			}
			if tt.wantMarker {
				require.FileExists(t, filepath.Join(dir, committedUploadMarker))
			}
		})
	}
}

func TestMediaSlotHonorsCancellation(t *testing.T) {
	for _, slots := range []chan struct{}{mediaUploadSlots, materialDecodeSlots} {
		for i := 0; i < cap(slots); i++ {
			require.NoError(t, takeMediaSlot(t.Context(), slots))
		}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		err := takeMediaSlot(ctx, slots)
		cancel()
		for i := 0; i < cap(slots); i++ {
			<-slots
		}
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}
}

func TestRecoveryRejectsSymlinkedUploadNamespace(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	dir := filepath.Join(outside, uuid.NewString())
	require.NoError(t, os.Mkdir(dir, 0o700))
	if err := os.Symlink(outside, filepath.Join(root, uploadDirectory)); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	require.Error(t, recoverUploads(t.Context(), nil, root, time.Now(), NewService(nil, nil).logger))
	require.DirExists(t, dir)
}

func TestCommittedUploadCleanup(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		referenced, payload, removed bool
	}{
		{"retained database row", true, false, false},
		{"committed payload", false, true, false},
		{"collected payload", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, uploadDirectory, uuid.NewString())
			require.NoError(t, os.MkdirAll(dir, 0700))
			require.NoError(t, markUploadCommitted(dir))
			if tc.payload {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "file"), []byte("keep"), 0600))
			}
			now := time.Now()
			old := now.Add(-abandonedUploadAge - time.Hour)
			require.NoError(t, os.Chtimes(dir, old, old))
			db := &recoveryTestDB{locks: []bool{true}, reference: func(string, string) (bool, error) { return tc.referenced, nil }}
			require.NoError(t, recoverUploads(t.Context(), db, root, now, NewService(nil, nil).logger))
			if tc.removed {
				require.NoDirExists(t, dir)
				return
			}
			require.FileExists(t, filepath.Join(dir, committedUploadMarker))
			if tc.payload {
				require.FileExists(t, filepath.Join(dir, "file"))
			}
		})
	}
}
