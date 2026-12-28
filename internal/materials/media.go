package materials

import (
	"context"
	"fmt"
	"os"

	"github.com/google/uuid"
)

// Only material images have trusted inline MIME types. Generic attachments
// are opaque and may predate material_images.
func documentMedia(ctx context.Context, q *Queries, contents []Content) (map[uuid.UUID]mediaResource, error) {
	var ids []uuid.UUID
	for _, c := range contents {
		if c.Type == "MEDIA" {
			ids = append(ids, c.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	images, err := q.DocumentImages(ctx, ids)
	if err != nil {
		return nil, err
	}
	metadata := make(map[uuid.UUID]mediaResource, len(ids))
	for _, image := range images {
		metadata[image.ContentID] = mediaResource{MIMEType: image.MimeType, SizeBytes: image.SizeBytes, Width: image.Width, Height: image.Height, SHA256: image.Sha256}
	}
	for _, c := range contents {
		if _, ok := metadata[c.ID]; ok || c.Type != "MEDIA" {
			continue
		}
		info, err := os.Stat(c.Content)
		if err != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: unavailable media %s", ErrInvalidReference, c.ID)
		}
		metadata[c.ID] = mediaResource{MIMEType: "application/octet-stream", SizeBytes: info.Size()}
	}
	return metadata, nil
}
