package content

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sciedu-backend/internal/resourcecreate"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

const uploadDirectory = ".uploads"
const committedUploadMarker = ".committed"

// Failed uploads are separate from detached course resources. Use the
// contract's conservative seven-day window for interrupted upload recovery.
const abandonedUploadAge = 168 * time.Hour

func lockUploadDirectory(ctx context.Context, tx pgx.Tx, id uuid.UUID) (bool, error) {
	hash := sha256.Sum256([]byte("sciedu:media-upload:" + id.String()))
	return resourcecreate.New(tx).TryLockCreation(ctx, int64(binary.BigEndian.Uint64(hash[:8])))
}

type uploadTransactions interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

func RunUploadRecovery(ctx context.Context, db uploadTransactions, logger *zap.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		if err := recoverUploads(ctx, db, defaultUploadDir, time.Now(), logger); err != nil && ctx.Err() == nil {
			logger.Warn("scan interrupted media uploads", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func recoverUploads(ctx context.Context, db uploadTransactions, root string, now time.Time, logger *zap.Logger) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	namespace := filepath.Join(root, uploadDirectory)
	mediaRoot, err := os.OpenRoot(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = mediaRoot.Close() }() // Closing the directory handle cannot change recovery's result.
	namespaceInfo, err := mediaRoot.Lstat(uploadDirectory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !namespaceInfo.IsDir() {
		return errors.New("media upload namespace is not a directory")
	}
	uploads, err := mediaRoot.OpenRoot(uploadDirectory)
	if err != nil {
		return err
	}
	defer func() { _ = uploads.Close() }()
	opened, err := uploads.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(namespaceInfo, opened) {
		return errors.New("media upload namespace changed during open")
	}
	entries, err := fs.ReadDir(uploads.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		id, err := uuid.Parse(entry.Name())
		if err != nil || id.String() != entry.Name() || !entry.IsDir() {
			continue
		}
		dir := filepath.Join(namespace, entry.Name())
		// DirEntry.Info may resolve metadata relative to the working directory.
		candidate, err := uploads.Lstat(entry.Name())
		if err != nil || !candidate.IsDir() || now.Sub(candidate.ModTime()) < abandonedUploadAge {
			continue
		}
		marker := filepath.Join(entry.Name(), committedUploadMarker)
		if _, err := uploads.Lstat(marker); !errors.Is(err, os.ErrNotExist) && !markerOnly(uploads, entry.Name()) {
			continue
		}
		err = pgx.BeginTxFunc(ctx, db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
			locked, err := lockUploadDirectory(ctx, tx, id)
			if err != nil || !locked {
				return err
			}
			info, err := uploads.Lstat(entry.Name())
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if !info.IsDir() || !os.SameFile(candidate, info) || now.Sub(info.ModTime()) < abandonedUploadAge {
				return nil
			}
			_, err = uploads.Lstat(marker)
			marked := err == nil
			if marked && !markerOnly(uploads, entry.Name()) {
				return nil
			}
			if !marked && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			// The upload and its replay commit atomically with this row. The
			// lock excludes any transaction still writing to this directory.
			prefix := strings.TrimRight(toStoredPath(dir), "/") + "/"
			abs, err := filepath.Abs(dir)
			if err != nil {
				return err
			}
			referenced, err := New(tx).HasMediaUploadReference(ctx, prefix, toStoredPath(abs)+"/")
			if err != nil {
				return err
			}
			if marked {
				// Only remove the known marker and an empty directory. Retain
				// committed payloads and any entries that changed during the scan.
				if referenced {
					return nil
				}
				if err := uploads.Remove(marker); err != nil {
					return err
				}
				return uploads.Remove(entry.Name())
			}
			if referenced {
				f, err := uploads.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
				if err != nil {
					return err
				}
				return f.Close()
			}
			return uploads.RemoveAll(entry.Name())
		})
		if err != nil {
			logger.Warn("reconcile media upload", zap.String("uploadId", entry.Name()), zap.Error(err))
		}
	}
	return nil
}

func markUploadCommitted(dir string) error {
	file, err := os.OpenFile(filepath.Join(dir, committedUploadMarker), os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("mark committed media upload: %w", err)
	}
	return file.Close()
}

// The collector unlinks a file before committing its row deletion. A marker
// alone is eligible only after recovery also rechecks the DB under the lock.
func markerOnly(uploads *os.Root, name string) bool {
	dir, err := openExistingUploadDirectory(uploads, name)
	if err != nil {
		return false
	}
	defer func() { _ = dir.Close() }()
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil || len(entries) != 1 || entries[0].Name() != committedUploadMarker {
		return false
	}
	info, err := dir.Lstat(committedUploadMarker)
	return err == nil && info.Mode().IsRegular() && info.Size() == 0
}
