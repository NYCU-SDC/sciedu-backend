package content

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

func materialWebP(t *testing.T) []byte {
	t.Helper()
	// gopher-doc.1bpp.lossless.webp from golang.org/x/image/testdata.
	webpData, err := base64.StdEncoding.DecodeString("UklGRrIBAABXRUJQVlA4TKUBAAAvSsAYAA8w//M///MfeJAkbXvaSG7m8Q3GfYSBJekwQztm/IcZlgwnmWImn2BK7aFmBtnVir6q//8VOkFE/xm4baTIu8c48ArEo6+B3zFKYln3pqClSCKX0begFTAXFOLXHSyF8cCNcZEG4OywuA4KVVfJCiArU7GAgJI8+lJP/OKMT/fBAjevg1cYB7YVkFuWga2lyPi5I0HFy5YTpWIHg0RZpkniRVW9odHAKOwosWuOGdxIyn2OvaCDvhg/we6TwadPBPbqBV58MsLmMJ8yZnOWk8SRz4N+QoyPL+MnamzMvcE1rHNEr91F9GKZPVUcS9w7PhhH36suB9qPeYb/oLk6cuTiJ0wOK3m5h1cKjW6EVZCYMK7dxcKCBdgP9HkKr9gkAO2P8GKZGWVdIAatQa+1IDpt6qyorVwdy01xdW8Jkfk6xjEXmVQQ+HQdFr6OKhIN34dXWq0+0qr6EJSCeeVLH9+gvGTLyqM65PQ44ihzlTXxQKjKbAvshXgir7Lil9w4L2bvMycmjQcqXaMCO6BlY28i+FOLzbfI1vEqxAhotocAAA==")
	require.NoError(t, err)
	return webpData
}

func TestValidateMaterialImage(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 2, 3))
	var jpegData, pngData, gifData bytes.Buffer
	require.NoError(t, jpeg.Encode(&jpegData, img, nil))
	require.NoError(t, png.Encode(&pngData, img))
	require.NoError(t, gif.Encode(&gifData, img, nil))
	webpData := materialWebP(t)
	// Keep the VP8L header and adjust the RIFF/chunk lengths, but omit pixels.
	headerOnlyWebP := bytes.Clone(webpData[:26])
	headerOnlyWebP[4], headerOnlyWebP[5] = 18, 0
	headerOnlyWebP[16], headerOnlyWebP[17], headerOnlyWebP[25] = 5, 0, 0
	readErr := errors.New("test read failure")

	tests := []struct {
		name          string
		data          []byte
		mime          string
		width, height int32
		wantErr       error
	}{
		{name: "jpeg", data: jpegData.Bytes(), mime: "image/jpeg", width: 2, height: 3},
		{name: "png", data: pngData.Bytes(), mime: "image/png", width: 2, height: 3},
		{name: "static webp", data: webpData, mime: "image/webp", width: 75, height: 100},
		{name: "empty", wantErr: errEmptyMediaContent},
		{name: "text", data: []byte("not an image"), wantErr: errUnsupportedMaterialImage},
		{name: "svg", data: []byte("<svg xmlns='http://www.w3.org/2000/svg'/>"), wantErr: errUnsupportedMaterialImage},
		{name: "html", data: []byte("<html></html>"), wantErr: errUnsupportedMaterialImage},
		{name: "gif", data: gifData.Bytes(), wantErr: errUnsupportedMaterialImage},
		{name: "invalid jpeg header", data: []byte("\xff\xd8junk"), wantErr: errInvalidMaterialImage},
		{name: "invalid webp header", data: []byte("RIFF\x04\x00\x00\x00WEBP"), wantErr: errInvalidMaterialImage},
		{name: "truncated jpeg", data: jpegData.Bytes()[:jpegData.Len()-2], wantErr: errInvalidMaterialImage},
		{name: "truncated png", data: pngData.Bytes()[:pngData.Len()-8], wantErr: errInvalidMaterialImage},
		{name: "truncated webp", data: webpData[:len(webpData)-2], wantErr: errInvalidMaterialImage},
		{name: "webp header without pixels", data: headerOnlyWebP, wantErr: errInvalidMaterialImage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := validateMaterialImage(bytes.NewReader(tt.data))
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.mime, got.MIMEType)
			require.Equal(t, tt.width, got.Width)
			require.Equal(t, tt.height, got.Height)
			require.Equal(t, int64(len(tt.data)), got.SizeBytes)
			require.Equal(t, sha256.Sum256(tt.data), got.SHA256)
			original, err := io.ReadAll(got.Reader())
			require.NoError(t, err)
			require.Equal(t, tt.data, original)
		})
	}
	t.Run("reader error after complete image", func(t *testing.T) {
		src := io.MultiReader(bytes.NewReader(pngData.Bytes()), iotest.ErrReader(readErr))
		_, err := validateMaterialImage(src)
		require.ErrorIs(t, err, readErr)
	})
}

func TestValidateMaterialImageSize(t *testing.T) {
	for _, tt := range []struct {
		name     string
		extra    int64
		wantRead int64
		wantErr  error
	}{
		{"at limit", 0, maxMaterialImageBytes, errUnsupportedMaterialImage},
		{"one byte over", 1, maxMaterialImageBytes + 1, errMediaContentTooLarge},
		{"bounded read of much larger input", maxMaterialImageBytes, maxMaterialImageBytes + 1, errMediaContentTooLarge},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Generate input on demand so the fixture doesn't allocate another buffer.
			size := int64(maxMaterialImageBytes) + tt.extra
			src := io.LimitReader(zeroImageReader{}, size).(*io.LimitedReader)
			_, err := validateMaterialImage(src)
			require.ErrorIs(t, err, tt.wantErr)
			require.Equal(t, tt.wantRead, size-src.N)
		})
	}
}

type zeroImageReader struct{}

func (zeroImageReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestMaterialImageDimensions(t *testing.T) {
	for _, tt := range []struct {
		name          string
		width, height int
		wantErr       error
	}{
		{"at limit", 8000, 5000, nil},
		{"one pixel over", maxMaterialImagePixels + 1, 1, errMaterialImagePixelLimit},
		{"multiplication overflow", math.MaxInt, math.MaxInt, errMaterialImagePixelLimit},
		{"zero dimension", 0, 1, errInvalidMaterialImage},
		{"negative dimension", 1, -1, errInvalidMaterialImage},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.ErrorIs(t, validateMaterialImageDimensions(tt.width, tt.height), tt.wantErr)
		})
	}

	t.Run("oversized webp canvas rejected before decoding", func(t *testing.T) {
		// VP8X canvas 8001 x 5000 with no pixel chunk.
		src := strings.NewReader("RIFF\x16\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x00\x00\x00\x00\x40\x1f\x00\x87\x13\x00")
		_, err := validateMaterialImage(src)
		require.ErrorIs(t, err, errMaterialImagePixelLimit)
	})
}
