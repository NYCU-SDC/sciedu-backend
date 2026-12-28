package content

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"sciedu-backend/internal/resourcecreate"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"go.uber.org/zap"
)

const materialImagePurpose = "material-image"

type mediaDownload struct {
	path     string
	mimeType string
}

type materialImageResponse struct {
	ID        uuid.UUID `json:"id"`
	Type      string    `json:"type"`
	URL       string    `json:"url"`
	MIMEType  string    `json:"mimeType"`
	SizeBytes int64     `json:"sizeBytes"`
	Width     int32     `json:"width"`
	Height    int32     `json:"height"`
	SHA256    string    `json:"sha256"`
}

type stagedMedia struct {
	tempPath  string
	finalPath string
	digest    [sha256.Size]byte
	published bool
}

func stageMedia(upload MediaUploadRequest) (*stagedMedia, error) {
	if upload.Content == nil {
		return nil, errEmptyMediaContent
	}
	dir := upload.Dir
	if dir == "" {
		dir = defaultMediaDir
	}
	limit := mediaUploadLimit(upload.MaxBytes)
	ext := sanitizeExt(filepath.Ext(upload.Filename))

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create media directory: %w", err)
	}
	file, err := os.CreateTemp(dir, "upload-*")
	if err != nil {
		return nil, fmt.Errorf("create staged media: %w", err)
	}
	staged := &stagedMedia{tempPath: file.Name(), finalPath: filepath.Join(dir, uuid.NewString()+ext)}
	keep := false
	defer func() {
		_ = file.Close()
		if !keep {
			_ = os.Remove(staged.tempPath)
		}
	}()

	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(upload.Content, limit+1))
	if err != nil {
		return nil, fmt.Errorf("write staged media: %w", err)
	}
	if written == 0 {
		return nil, errEmptyMediaContent
	}
	if written > limit {
		return nil, errMediaContentTooLarge
	}
	if err := file.Sync(); err != nil {
		return nil, fmt.Errorf("sync staged media: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("close staged media: %w", err)
	}
	hash.Sum(staged.digest[:0])
	keep = true
	return staged, nil
}

func (s *stagedMedia) publish() error {
	if err := os.Rename(s.tempPath, s.finalPath); err != nil {
		return fmt.Errorf("publish staged media: %w", err)
	}
	s.published = true
	// Sync the directory entry before the database can commit a reference.
	// Windows does not support syncing directory handles via os.File.Sync.
	if runtime.GOOS != "windows" {
		dir := filepath.Dir(s.finalPath)
		if err := syncMediaDirectory(dir); err != nil {
			return err
		}
		return syncMediaDirectory(filepath.Dir(dir))
	}
	return nil
}

func syncMediaDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open media directory: %w", err)
	}
	// Sync reports durability failures. Closing this read-only handle is best-effort.
	defer func() { _ = dir.Close() }()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync media directory: %w", err)
	}
	return nil
}

type mediaInput func(string, func() error) (MediaUploadRequest, string, error)

// Cap aggregate spool space and full decodes independently.
var mediaUploadSlots = make(chan struct{}, 4)
var materialDecodeSlots = make(chan struct{}, 2)

func takeMediaSlot(ctx context.Context, slots chan struct{}) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case slots <- struct{}{}:
		return nil
	}
}

func (s *Service) runMediaCreation(ctx context.Context, runner *resourcecreate.Runner, scope resourcecreate.Scope, root string, load mediaInput) (resourcecreate.Response, error) {
	if err := takeMediaSlot(ctx, mediaUploadSlots); err != nil {
		return resourcecreate.Response{}, err
	}
	defer func() { <-mediaUploadSlots }()
	if root == "" {
		root = defaultMediaDir
	}
	id := uuid.New()
	dir := filepath.Join(root, uploadDirectory, id.String())
	var upload MediaUploadRequest
	var purpose, digest string
	var createdDir, published bool
	ensureDirectory := func() error {
		if createdDir {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			return err
		}
		info, err := os.Lstat(filepath.Dir(dir))
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errors.New("media upload namespace is not a directory")
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			return err
		}
		createdDir = true
		return nil
	}
	prepare := func(tx pgx.Tx) (any, error) {
		locked, err := lockUploadDirectory(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		if !locked {
			return nil, errors.New("media upload directory is busy")
		}
		upload, purpose, err = load(dir, ensureDirectory)
		if err != nil {
			return nil, err
		}
		upload.Dir = dir
		if purpose == materialImagePurpose {
			upload.MaxBytes = maxMaterialImageBytes
		}
		if upload.Content == nil {
			return nil, errEmptyMediaContent
		}
		file, ok := upload.Content.(io.ReadSeeker)
		if !ok {
			return nil, errors.New("multipart media is not seekable")
		}
		digest, err = hashMediaUpload(file, mediaUploadLimit(upload.MaxBytes))
		if err != nil {
			return nil, err
		}
		return struct {
			Purpose string
			SHA256  string
		}{purpose, digest}, nil
	}

	response, err := runner.RunPrepared(ctx, scope, prepare, func(tx pgx.Tx) (resourcecreate.Response, error) {
		var img materialImage
		if purpose == materialImagePurpose {
			if err := takeMediaSlot(ctx, materialDecodeSlots); err != nil {
				return resourcecreate.Response{}, err
			}
			var err error
			func() {
				defer func() { <-materialDecodeSlots }()
				img, err = validateMaterialImage(upload.Content)
			}()
			if err != nil {
				return resourcecreate.Response{}, err
			}
			if hex.EncodeToString(img.SHA256[:]) != digest {
				return resourcecreate.Response{}, errors.New("media bytes changed before validation")
			}
			upload.Content = img.Reader()
			upload.Filename = map[string]string{"image/png": "image.png", "image/jpeg": "image.jpg", "image/webp": "image.webp"}[img.MIMEType]
		}

		if err := ensureDirectory(); err != nil {
			return resourcecreate.Response{}, err
		}
		staged, err := prepareMediaFile(upload, digest)
		if err != nil {
			return resourcecreate.Response{}, err
		}
		if err := staged.publish(); err != nil {
			return resourcecreate.Response{}, err
		}
		published = true
		if runtime.GOOS != "windows" {
			// Sync the newly created .uploads entry as well as the attempt
			// and file entries synced by publish.
			if err := syncMediaDirectory(root); err != nil {
				return resourcecreate.Response{}, err
			}
			if err := syncMediaDirectory(filepath.Dir(root)); err != nil {
				return resourcecreate.Response{}, err
			}
		}

		q := New(tx)
		item, err := q.CreateOwnedMediaContent(ctx, CreateOwnedMediaContentParams{
			Content: toStoredPath(staged.finalPath), CreatorID: pgtype.UUID{Bytes: scope.Actor, Valid: true},
		})
		if err != nil {
			return resourcecreate.Response{}, fmt.Errorf("create owned media: %w", err)
		}
		if purpose != materialImagePurpose {
			return resourcecreate.Created(toContentResponse(item))
		}
		if err := q.CreateMaterialImage(ctx, CreateMaterialImageParams{
			ContentID: item.ID, MimeType: img.MIMEType, SizeBytes: img.SizeBytes,
			Width: img.Width, Height: img.Height, Sha256: digest,
		}); err != nil {
			return resourcecreate.Response{}, fmt.Errorf("save image metadata: %w", err)
		}
		return resourcecreate.Created(materialImageResponse{
			ID: item.ID, Type: "MEDIA", URL: "/api/content/media/" + item.ID.String(),
			MIMEType: img.MIMEType, SizeBytes: img.SizeBytes, Width: img.Width, Height: img.Height, SHA256: digest,
		})
	})
	if upload.spool != nil {
		_ = upload.spool.Close()
	}
	switch {
	case !createdDir:
	case published && errors.Is(err, resourcecreate.ErrCommitOutcomeUnknown):
		s.logger.Error("media commit outcome unknown; retaining upload for recovery", zap.String("uploadId", id.String()), zap.Error(err))
	case published && err == nil:
		if markErr := markUploadCommitted(dir); markErr != nil {
			s.logger.Warn("mark committed upload for recovery", zap.Error(markErr))
		}
	default:
		if removeErr := os.RemoveAll(dir); removeErr != nil {
			s.logger.Warn("remove failed or replayed media upload", zap.Error(removeErr))
		}
	}
	return response, err
}

func prepareMediaFile(upload MediaUploadRequest, digest string) (*stagedMedia, error) {
	if upload.spool != nil {
		if err := upload.spool.Sync(); err != nil {
			return nil, err
		}
		if err := upload.spool.Close(); err != nil {
			return nil, err
		}
		return &stagedMedia{
			tempPath:  upload.spool.Name(),
			finalPath: filepath.Join(upload.Dir, uuid.NewString()+sanitizeExt(filepath.Ext(upload.Filename))),
		}, nil
	}
	staged, err := stageMedia(upload)
	if err != nil {
		return nil, err
	}
	if hex.EncodeToString(staged.digest[:]) != digest {
		return nil, errors.New("media bytes changed before staging")
	}
	return staged, nil
}

func mediaUploadLimit(limit int64) int64 {
	if limit <= 0 {
		return defaultMaxMediaUploadBytes
	}
	return limit
}

func hashMediaUpload(file io.ReadSeeker, limit int64) (string, error) {
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(file, limit+1))
	if err != nil {
		return "", fmt.Errorf("hash multipart media: %w", err)
	}
	if n == 0 {
		return "", errEmptyMediaContent
	}
	if n > limit {
		return "", errMediaContentTooLarge
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("rewind multipart media: %w", err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (s *Service) removeUploadFile(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.logger.Warn("remove staged media file", zap.String("path", path), zap.Error(err))
	}
}
