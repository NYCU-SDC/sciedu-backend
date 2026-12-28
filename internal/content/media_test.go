package content

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sciedu-backend/internal/auth"
	"sciedu-backend/internal/resourcecreate"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStalledUploadReleasesAdmissionAndSpool(t *testing.T) {
	before := mediaUploadReadTimeout
	mediaUploadReadTimeout = 500 * time.Millisecond
	t.Cleanup(func() { mediaUploadReadTimeout = before })
	root := t.TempDir()
	db := &mediaTestDB{id: uuid.New()}
	h := NewHandler(&fakeHandlerService{}, nil)
	h.createMedia = func(ctx context.Context, scope resourcecreate.Scope, load mediaInput) (resourcecreate.Response, error) {
		return NewService(nil, nil).runMediaCreation(ctx, resourcecreate.NewRunner(db), scope, root, load)
	}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, nil, auth.NewAuthorizer(contentRoleQuerier{auth.ADMIN}, nil))
	actor := uuid.New()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(auth.ContextWithUserID(r.Context(), actor)))
	}))
	defer server.Close()
	conn, err := net.Dial("tcp", strings.TrimPrefix(server.URL, "http://"))
	require.NoError(t, err)
	defer func() { assert.NoError(t, conn.Close()) }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(4*time.Second)))
	_, err = fmt.Fprintf(conn, "POST /api/content/media HTTP/1.1\r\nHost: test\r\nConnection: close\r\nContent-Type: multipart/form-data; boundary=stall\r\nContent-Length: 2097152\r\nIdempotency-Key: %s\r\n\r\n--stall\r\nContent-Disposition: form-data; name=\"content\"; filename=\"file.bin\"\r\n\r\n", uuid.NewString())
	require.NoError(t, err)
	_, err = io.CopyN(conn, zeroImageReader{}, (1<<20)+4096)
	require.NoError(t, err)
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, res.Body.Close()) }()
	require.Equal(t, http.StatusBadRequest, res.StatusCode)
	require.Empty(t, mediaUploadSlots)
	require.EqualValues(t, 1, db.rollbacks.Load())
	dirs, err := os.ReadDir(filepath.Join(root, uploadDirectory))
	require.NoError(t, err)
	require.Empty(t, dirs)
}

type mediaTestDB struct {
	id              uuid.UUID
	actor           uuid.UUID
	path            string
	image           CreateMaterialImageParams
	hash, body      []byte
	status          int32
	failInsert      bool
	loseCommitReply bool
	inserts         int
	commits         int
	rollbacks       atomic.Int32
}

type mediaTestTx struct {
	pgx.Tx
	db         *mediaTestDB
	hash, body []byte
	status     int32
}

type mediaTestRow func(...any) error

func (row mediaTestRow) Scan(dest ...any) error { return row(dest...) }

func (db *mediaTestDB) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	return &mediaTestTx{db: db}, nil
}

func (tx *mediaTestTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	return mediaTestRow(func(dest ...any) error {
		switch {
		case strings.Contains(sql, "pg_try_advisory_xact_lock"):
			*dest[0].(*bool) = true
		case strings.Contains(sql, "FROM resource_creation_replays"):
			if tx.db.body == nil {
				return pgx.ErrNoRows
			}
			*dest[0].(*[]byte), *dest[1].(*int32), *dest[2].(*[]byte) = tx.db.hash, tx.db.status, tx.db.body
		case strings.Contains(sql, "INSERT INTO contents"):
			tx.db.inserts++
			tx.db.path = args[0].(string)
			tx.db.actor = args[1].(pgtype.UUID).Bytes
			if tx.db.failInsert {
				return errors.New("insert failed")
			}
			*dest[0].(*uuid.UUID), *dest[1].(*string), *dest[2].(*string) = tx.db.id, "MEDIA", tx.db.path
			*dest[3].(*pgtype.UUID) = args[1].(pgtype.UUID)
		default:
			return errors.New("unexpected media query")
		}
		return nil
	})
}

func (tx *mediaTestTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	switch {
	case strings.Contains(sql, "INSERT INTO material_images"):
		tx.db.image = CreateMaterialImageParams{
			ContentID: args[0].(uuid.UUID), MimeType: args[1].(string), SizeBytes: args[2].(int64),
			Width: args[3].(int32), Height: args[4].(int32), Sha256: args[5].(string),
		}
	case strings.Contains(sql, "INSERT INTO resource_creation_replays"):
		tx.hash, tx.status, tx.body = args[4].([]byte), args[5].(int32), args[6].([]byte)
	default:
		return pgconn.CommandTag{}, errors.New("unexpected media exec")
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (tx *mediaTestTx) Commit(context.Context) error {
	tx.db.hash, tx.db.status, tx.db.body = tx.hash, tx.status, tx.body
	tx.db.commits++
	if tx.db.loseCommitReply {
		return errors.New("connection lost after commit")
	}
	return nil
}

func (tx *mediaTestTx) Rollback(context.Context) error {
	tx.db.rollbacks.Add(1)
	return nil
}

func materialPNG(t *testing.T) []byte {
	t.Helper()
	var data bytes.Buffer
	require.NoError(t, png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	return data.Bytes()
}

func mediaRequest(t *testing.T, file []byte, purpose, key string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("content", "misleading.svg")
	require.NoError(t, err)
	_, err = part.Write(file)
	require.NoError(t, err)
	if purpose != "" {
		require.NoError(t, form.WriteField("purpose", purpose))
	}
	require.NoError(t, form.Close())
	req := httptest.NewRequest(http.MethodPost, "/api/content/media", &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Idempotency-Key", key)
	return req
}

func runMediaRequest(t *testing.T, db *mediaTestDB, dir string, actor uuid.UUID, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	req = req.WithContext(auth.ContextWithUserID(req.Context(), actor))
	h := NewHandler(&fakeHandlerService{}, nil)
	service := NewService(nil, nil)
	runner := resourcecreate.NewRunner(db)
	h.createMedia = func(ctx context.Context, scope resourcecreate.Scope, load mediaInput) (resourcecreate.Response, error) {
		return service.runMediaCreation(ctx, runner, scope, dir, load)
	}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, nil, auth.NewAuthorizer(contentRoleQuerier{auth.ADMIN}, nil))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestMaterialMediaUploadReplay(t *testing.T) {
	dir, actor, key := t.TempDir(), uuid.New(), uuid.NewString()
	db := &mediaTestDB{id: uuid.New()}
	data := materialPNG(t)
	req := func() *http.Request { return mediaRequest(t, data, materialImagePurpose, key) }
	first := runMediaRequest(t, db, dir, actor, req())
	require.Equal(t, http.StatusCreated, first.Code, first.Body.String())
	var image materialImageResponse
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &image))
	digest := sha256.Sum256(data)
	require.Equal(t, materialImageResponse{
		ID: db.id, Type: "MEDIA", URL: "/api/content/media/" + db.id.String(), MIMEType: "image/png",
		SizeBytes: int64(len(data)), Width: 2, Height: 3, SHA256: hex.EncodeToString(digest[:]),
	}, image)
	require.Equal(t, actor, db.actor)
	require.Equal(t, image.SHA256, db.image.Sha256)
	require.NotContains(t, first.Body.String(), "creator")
	require.NotContains(t, first.Body.String(), "misleading")
	require.Equal(t, ".png", filepath.Ext(db.path))
	stored, err := os.ReadFile(db.path)
	require.NoError(t, err)
	require.Equal(t, data, stored)

	// A successful replay must work even when every decode slot is occupied.
	for i := 0; i < cap(materialDecodeSlots); i++ {
		require.NoError(t, takeMediaSlot(t.Context(), materialDecodeSlots))
	}
	replayCtx, cancel := context.WithTimeout(t.Context(), time.Second)
	replay := runMediaRequest(t, db, dir, actor, req().WithContext(replayCtx))
	cancel()
	for i := 0; i < cap(materialDecodeSlots); i++ {
		<-materialDecodeSlots
	}
	require.Equal(t, first.Code, replay.Code)
	require.Equal(t, first.Body.String(), replay.Body.String())
	conflict := runMediaRequest(t, db, dir, actor, mediaRequest(t, data, "", key))
	require.Equal(t, http.StatusConflict, conflict.Code)
	require.Contains(t, conflict.Body.String(), "IDEMPOTENCY_KEY_REUSED")
	differentFile := append(bytes.Clone(data), 0)
	conflict = runMediaRequest(t, db, dir, actor, mediaRequest(t, differentFile, materialImagePurpose, key))
	require.Equal(t, http.StatusConflict, conflict.Code)
	require.Equal(t, 1, db.inserts)
	files, err := os.ReadDir(filepath.Join(dir, uploadDirectory))
	require.NoError(t, err)
	require.Len(t, files, 1)
}

func TestMaterialMediaUploadOtherSupportedFormats(t *testing.T) {
	var jpegData bytes.Buffer
	require.NoError(t, jpeg.Encode(&jpegData, image.NewRGBA(image.Rect(0, 0, 2, 3)), nil))
	for _, tt := range []struct {
		mime, extension string
		data            []byte
		width, height   int32
	}{
		{"image/jpeg", ".jpg", jpegData.Bytes(), 2, 3},
		{"image/webp", ".webp", materialWebP(t), 75, 100},
	} {
		t.Run(tt.mime, func(t *testing.T) {
			db := &mediaTestDB{id: uuid.New()}
			rec := runMediaRequest(t, db, t.TempDir(), uuid.New(), mediaRequest(t, tt.data, materialImagePurpose, uuid.NewString()))
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			var uploaded materialImageResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &uploaded))
			require.Equal(t, tt.mime, uploaded.MIMEType)
			require.Equal(t, tt.width, uploaded.Width)
			require.Equal(t, tt.height, uploaded.Height)
			require.Equal(t, tt.extension, filepath.Ext(db.path))
		})
	}
}

func TestMediaCreationRequiresUUIDKey(t *testing.T) {
	for _, tt := range []struct{ name, key string }{
		{"missing", ""},
		{"malformed", "not-a-uuid"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := &mediaTestDB{id: uuid.New()}
			dir := t.TempDir()
			req := mediaRequest(t, materialPNG(t), materialImagePurpose, tt.key)
			if tt.key == "" {
				req.Header.Del("Idempotency-Key")
			}
			rec := runMediaRequest(t, db, dir, uuid.New(), req)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
			require.Contains(t, rec.Body.String(), "idempotency key must be a uuid")
			require.NoDirExists(t, filepath.Join(dir, uploadDirectory))
		})
	}
}

func TestMaterialMediaRejectsInvalidUploads(t *testing.T) {
	for _, tt := range []struct {
		name, purpose string
		data          []byte
		status        int
		problem       string
	}{
		{"invalid purpose", "thumbnail", []byte("image"), 400, ""},
		{"svg", materialImagePurpose, []byte("<svg/>"), 415, "UNSUPPORTED_MEDIA"},
		{"html", materialImagePurpose, []byte("<html><body>not an image</body></html>"), 415, "UNSUPPORTED_MEDIA"},
		{"corrupt", materialImagePurpose, []byte("\xff\xd8bad"), 400, ""},
		{"too many pixels", materialImagePurpose, []byte("RIFF\x16\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x00\x00\x00\x00\x40\x1f\x00\x87\x13\x00"), 413, "MEDIA_TOO_LARGE"},
		{"too large", materialImagePurpose, make([]byte, maxMaterialImageBytes+1), 413, "MEDIA_TOO_LARGE"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := &mediaTestDB{id: uuid.New()}
			rec := runMediaRequest(t, db, t.TempDir(), uuid.New(), mediaRequest(t, tt.data, tt.purpose, uuid.NewString()))
			require.Equal(t, tt.status, rec.Code, rec.Body.String())
			require.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
			require.Contains(t, rec.Body.String(), tt.problem)
			require.Zero(t, db.inserts)
		})
	}
}

func TestMaterialMultipartSizeIndependentOfFieldOrder(t *testing.T) {
	for _, purposeFirst := range []bool{true, false} {
		t.Run(fmt.Sprint(purposeFirst), func(t *testing.T) {
			var body bytes.Buffer
			w := multipart.NewWriter(&body)
			if purposeFirst {
				require.NoError(t, w.WriteField("purpose", materialImagePurpose))
			}
			part, err := w.CreateFormFile("content", "image.png")
			require.NoError(t, err)
			_, err = io.CopyN(part, zeroImageReader{}, maxMaterialImageBytes+1)
			require.NoError(t, err)
			if !purposeFirst {
				require.NoError(t, w.WriteField("purpose", materialImagePurpose))
			}
			require.NoError(t, w.Close())
			req := httptest.NewRequest(http.MethodPost, "/api/content/media", &body)
			req.Header.Set("Content-Type", w.FormDataContentType())
			req.Header.Set("Idempotency-Key", uuid.NewString())
			root := t.TempDir()
			db := &mediaTestDB{id: uuid.New()}
			got := runMediaRequest(t, db, root, uuid.New(), req)
			require.Equal(t, http.StatusRequestEntityTooLarge, got.Code, got.Body.String())
			require.Zero(t, db.inserts)
			files, err := os.ReadDir(filepath.Join(root, uploadDirectory))
			require.NoError(t, err)
			require.Empty(t, files)
		})
	}
}

func TestMediaFileRecovery(t *testing.T) {
	actor, key := uuid.New(), uuid.NewString()
	request := func() *http.Request { return mediaRequest(t, []byte("generic data"), "", key) }
	dir := t.TempDir()
	badDir := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(badDir, nil, 0o600))
	db := &mediaTestDB{id: uuid.New()}
	rec := runMediaRequest(t, db, badDir, actor, request())
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Zero(t, db.inserts)

	db.failInsert = true
	rec = runMediaRequest(t, db, dir, actor, request())
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.NoFileExists(t, db.path)
	require.Zero(t, db.commits)

	db.failInsert, db.loseCommitReply = false, true
	rec = runMediaRequest(t, db, dir, actor, request())
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.FileExists(t, db.path)
	require.Equal(t, 1, db.commits)

	// A committed replay needs no new storage writes.
	rec = runMediaRequest(t, db, badDir, actor, request())
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var media contentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &media))
	require.Equal(t, contentResponse{ID: db.id, Type: "MEDIA", Content: db.path}, media)
	require.Equal(t, 2, db.inserts)
}

type imageReadStub struct {
	*fakeHandlerService
	path string
}

func (r imageReadStub) MediaDownload(context.Context, uuid.UUID) (mediaDownload, error) {
	return mediaDownload{path: r.path, mimeType: "image/png"}, nil
}

func TestMaterialMediaDownload(t *testing.T) {
	data := materialPNG(t)
	path := filepath.Join(t.TempDir(), "image.png")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	svc := &fakeHandlerService{}
	h := NewHandler(svc, nil)
	h.reads = imageReadStub{fakeHandlerService: svc, path: path}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, nil, auth.NewAuthorizer(contentRoleQuerier{auth.ADMIN}, nil))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/content/media/"+uuid.NewString(), nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, data, rec.Body.Bytes())
	require.Equal(t, "image/png", rec.Header().Get("Content-Type"))
	require.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	require.Equal(t, len(data), rec.Body.Len())
	require.Equal(t, fmt.Sprint(len(data)), rec.Header().Get("Content-Length"))
	disposition, params, err := mime.ParseMediaType(rec.Header().Get("Content-Disposition"))
	require.NoError(t, err)
	require.Equal(t, "inline", disposition)
	require.Equal(t, "image.png", params["filename"])
}
