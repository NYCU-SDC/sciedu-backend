package content

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"

	"golang.org/x/image/webp"
)

const (
	maxMaterialImageBytes  = 10 << 20
	maxMaterialImagePixels = 40_000_000
)

var (
	errUnsupportedMaterialImage = errors.New("unsupported material image format")
	errInvalidMaterialImage     = errors.New("invalid material image data")
	errMaterialImagePixelLimit  = errors.New("material image exceeds pixel limit")
)

type materialImage struct {
	data      []byte
	MIMEType  string
	SizeBytes int64
	Width     int32
	Height    int32
	SHA256    [sha256.Size]byte
}

// Reader provides access to the original compressed bytes without copying them.
func (m materialImage) Reader() *bytes.Reader {
	return bytes.NewReader(m.data)
}

func validateMaterialImage(src io.Reader) (materialImage, error) {
	data, err := io.ReadAll(io.LimitReader(src, maxMaterialImageBytes+1))
	if len(data) > maxMaterialImageBytes {
		return materialImage{}, errMediaContentTooLarge
	}
	if err != nil {
		return materialImage{}, fmt.Errorf("read material image: %w", err)
	}
	if len(data) == 0 {
		return materialImage{}, errEmptyMediaContent
	}

	var mimeType string
	var decodeConfig func(io.Reader) (image.Config, error)
	var decode func(io.Reader) (image.Image, error)
	switch {
	case bytes.HasPrefix(data, []byte("\xff\xd8")):
		mimeType, decodeConfig, decode = "image/jpeg", jpeg.DecodeConfig, jpeg.Decode
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		mimeType, decodeConfig, decode = "image/png", png.DecodeConfig, png.Decode
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		// The decoder can finish at the image chunk, before later RIFF data.
		if uint64(binary.LittleEndian.Uint32(data[4:8]))+8 > uint64(len(data)) {
			return materialImage{}, fmt.Errorf("%w: truncated webp container", errInvalidMaterialImage)
		}
		mimeType, decodeConfig, decode = "image/webp", webp.DecodeConfig, webp.Decode
	default:
		return materialImage{}, errUnsupportedMaterialImage
	}

	reader := bytes.NewReader(data)
	config, err := decodeConfig(reader)
	if err != nil {
		return materialImage{}, fmt.Errorf("%w: decode dimensions: %v", errInvalidMaterialImage, err)
	}
	if err := validateMaterialImageDimensions(config.Width, config.Height); err != nil {
		return materialImage{}, err
	}

	reader.Reset(data)
	decoded, err := decode(reader)
	if err != nil {
		return materialImage{}, fmt.Errorf("%w: decode pixels: %v", errInvalidMaterialImage, err)
	}
	if bounds := decoded.Bounds(); bounds.Dx() != config.Width || bounds.Dy() != config.Height {
		return materialImage{}, fmt.Errorf("%w: decoded dimensions do not match the header", errInvalidMaterialImage)
	}

	return materialImage{
		data:      data,
		MIMEType:  mimeType,
		SizeBytes: int64(len(data)),
		Width:     int32(config.Width),
		Height:    int32(config.Height),
		SHA256:    sha256.Sum256(data),
	}, nil
}

func validateMaterialImageDimensions(width, height int) error {
	if width < 1 || height < 1 {
		return errInvalidMaterialImage
	}
	if width > maxMaterialImagePixels/height {
		return errMaterialImagePixelLimit
	}
	return nil
}
