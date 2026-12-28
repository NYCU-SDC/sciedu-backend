package content

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

var mediaUploadReadTimeout = 2 * time.Minute

func readMediaMultipart(r *http.Request, dir string, ensureDirectory func() error) (MediaUploadRequest, string, error) {
	reader, err := r.MultipartReader()
	if err != nil {
		return MediaUploadRequest{}, "", multipartInputError(err)
	}
	var upload MediaUploadRequest
	var purpose string
	var size int64
	ok := false
	defer func() {
		if !ok && upload.spool != nil {
			_ = upload.spool.Close()
		}
	}()
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return MediaUploadRequest{}, "", multipartInputError(err)
		}
		switch part.FormName() {
		case "purpose":
			if purpose != "" || part.FileName() != "" {
				return MediaUploadRequest{}, "", fmt.Errorf("%w: invalid media purpose", errInvalidContentPayload)
			}
			value, err := io.ReadAll(io.LimitReader(part, int64(len(materialImagePurpose)+1)))
			if err != nil {
				return MediaUploadRequest{}, "", multipartInputError(err)
			}
			if string(value) != materialImagePurpose {
				return MediaUploadRequest{}, "", fmt.Errorf("%w: invalid media purpose", errInvalidContentPayload)
			}
			purpose = materialImagePurpose
			if size > maxMaterialImageBytes {
				return MediaUploadRequest{}, "", errMediaContentTooLarge
			}
		case "content":
			if upload.Content != nil || part.FileName() == "" {
				return MediaUploadRequest{}, "", fmt.Errorf("%w: expected one content file", errInvalidContentPayload)
			}
			upload = MediaUploadRequest{
				Filename: uuid.NewString() + sanitizeExt(filepath.Ext(part.FileName())),
				MaxBytes: maxMediaUploadBytes,
			}
			limit := maxMediaUploadBytes
			if purpose == materialImagePurpose {
				limit = maxMaterialImageBytes
			}
			var prefix bytes.Buffer
			size, err = io.CopyN(&prefix, part, min(1<<20, limit+1))
			if size > limit {
				return MediaUploadRequest{}, "", errMediaContentTooLarge
			}
			if errors.Is(err, io.EOF) {
				upload.Content = bytes.NewReader(prefix.Bytes())
				continue
			}
			if err != nil {
				return MediaUploadRequest{}, "", multipartInputError(err)
			}
			if err := ensureDirectory(); err != nil {
				return MediaUploadRequest{}, "", err
			}
			file, err := os.OpenFile(filepath.Join(dir, "incoming"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return MediaUploadRequest{}, "", err
			}
			upload.Content, upload.spool = file, file
			if _, err := prefix.WriteTo(file); err != nil {
				return MediaUploadRequest{}, "", err
			}
			rest, err := io.Copy(file, io.LimitReader(part, limit+1-size))
			if err != nil {
				return MediaUploadRequest{}, "", multipartInputError(err)
			}
			size += rest
			if size > limit {
				return MediaUploadRequest{}, "", errMediaContentTooLarge
			}
			if _, err := file.Seek(0, io.SeekStart); err != nil {
				return MediaUploadRequest{}, "", err
			}
		default:
			if _, err := io.Copy(io.Discard, part); err != nil {
				return MediaUploadRequest{}, "", multipartInputError(err)
			}
		}
	}
	if upload.Content == nil {
		return MediaUploadRequest{}, "", fmt.Errorf("%w: missing multipart field 'content'", errInvalidContentPayload)
	}
	ok = true
	return upload, purpose, nil
}

func multipartInputError(err error) error {
	var large *http.MaxBytesError
	if errors.As(err, &large) {
		return errMediaContentTooLarge
	}
	var fileError *os.PathError
	if errors.As(err, &fileError) {
		return err
	}
	return fmt.Errorf("%w: invalid multipart body: %v", errInvalidContentPayload, err)
}
