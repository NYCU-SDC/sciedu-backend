package content

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

var errAmbiguousManagedMedia = errors.New("managed media file ownership cannot be established")

// The contents row must already be locked and eligibility rechecked in q.tx.
// Supported writers alone create entries in .uploads. Each upload uses a
// fresh attempt directory and creates one owning row; document copies reuse
// the Media ID. Any future writer that can adopt an existing file must first
// participate in this ownership and upload-lock protocol.
func (q postgresLifecycleTx) checkManagedMedia(ctx context.Context, r lifecycleResource, remove bool) error {
	return q.checkManagedMediaIn(ctx, defaultUploadDir, r, remove)
}

func (q postgresLifecycleTx) checkManagedMediaIn(ctx context.Context, root string, r lifecycleResource, remove bool) error {
	if r.kind != "MEDIA" || r.legacy || (remove && r.retired.IsZero()) || strings.ContainsAny(r.path, "\\\x00") {
		return errAmbiguousManagedMedia
	}
	path := filepath.FromSlash(r.path)
	attempt := filepath.Base(filepath.Dir(path))
	name := filepath.Base(path)
	attemptID, err := uuid.Parse(attempt)
	if err != nil || attemptID.String() != attempt {
		return errAmbiguousManagedMedia
	}
	ext := filepath.Ext(name)
	fileID, err := uuid.Parse(strings.TrimSuffix(name, ext))
	if err != nil || fileID.String()+ext != name || ext == "" || strings.ContainsAny(name, "/\\:\x00") ||
		toStoredPath(filepath.Join(root, uploadDirectory, attempt, name)) != r.path {
		return errAmbiguousManagedMedia
	}
	locked, err := lockUploadDirectory(ctx, q.tx, attemptID)
	if err != nil {
		return err
	}
	if !locked {
		return errAmbiguousManagedMedia
	}
	dir, err := openManagedAttempt(root, attempt)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var expected fs.FileInfo
	if dir != nil {
		defer func() { _ = dir.Close() }() // Handle cleanup does not change the removal result.
		entries, err := dir.Open(".")
		if err != nil {
			return err
		}
		names, readErr := entries.Readdirnames(3)
		closeErr := entries.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		for _, entry := range names {
			if entry != name && entry != committedUploadMarker {
				return errAmbiguousManagedMedia
			}
			info, err := dir.Lstat(entry)
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return errAmbiguousManagedMedia
			}
			if entry == name {
				expected = info
			}
		}
	}
	if err := q.checkOtherMediaClaims(ctx, r.id, path, expected); err != nil {
		return err
	}
	if expected == nil || !remove {
		return nil
	}
	current, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !current.Mode().IsRegular() || !os.SameFile(expected, current) {
		return errAmbiguousManagedMedia
	}
	if err := dir.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func openManagedAttempt(root, attempt string) (*os.Root, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errAmbiguousManagedMedia
	}
	opened, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = opened.Close() }()
	current, err := opened.Stat(".")
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, current) {
		return nil, errAmbiguousManagedMedia
	}
	namespace, err := openExistingUploadDirectory(opened, uploadDirectory)
	if err != nil {
		return nil, err
	}
	defer func() { _ = namespace.Close() }()
	return openExistingUploadDirectory(namespace, attempt)
}

func openExistingUploadDirectory(root *os.Root, name string) (*os.Root, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errAmbiguousManagedMedia
	}
	dir, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := dir.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = dir.Close() // Preserve the stat or ownership error.
		if err != nil {
			return nil, err
		}
		return nil, errAmbiguousManagedMedia
	}
	return dir, nil
}

func (q postgresLifecycleTx) checkOtherMediaClaims(ctx context.Context, id uuid.UUID, path string, expected fs.FileInfo) error {
	target, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if parent, err := filepath.EvalSymlinks(filepath.Dir(target)); err == nil {
		target = filepath.Join(parent, filepath.Base(target))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	rows, err := q.tx.Query(ctx, "SELECT content FROM contents WHERE type='MEDIA' AND id<>$1", id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var stored string
		if err := rows.Scan(&stored); err != nil {
			return err
		}
		if err := distinctManagedFile(target, filepath.FromSlash(stored), expected); err != nil {
			return err
		}
	}
	return rows.Err()
}

func distinctManagedFile(target, other string, expected fs.FileInfo) error {
	absolute, err := filepath.Abs(other)
	if err != nil {
		return err
	}
	if strings.EqualFold(target, absolute) {
		return errAmbiguousManagedMedia
	}
	// Resolve the parent even when the file was already removed. This also
	// detects aliases through a symlinked directory on a retry.
	parent, err := filepath.EvalSymlinks(filepath.Dir(absolute))
	if err == nil && strings.EqualFold(target, filepath.Join(parent, filepath.Base(absolute))) {
		return errAmbiguousManagedMedia
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	info, err := os.Stat(other)
	switch {
	case err == nil:
		if expected != nil && os.SameFile(expected, info) {
			return errAmbiguousManagedMedia
		}
	case errors.Is(err, fs.ErrNotExist):
		if entry, err := os.Lstat(other); err == nil && entry.Mode()&os.ModeSymlink != 0 {
			return errAmbiguousManagedMedia
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	default:
		return fmt.Errorf("check media path ownership: %w", err)
	}
	return nil
}
