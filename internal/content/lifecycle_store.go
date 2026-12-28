package content

import (
	"context"

	"github.com/google/uuid"
)

func (q *Queries) CheckContentDeletion(ctx context.Context, id uuid.UUID) (string, error) {
	var outcome string
	err := q.db.QueryRow(ctx, "SELECT retire_content($1)", id).Scan(&outcome)
	return outcome, err
}

func (q *Queries) isMediaRetired(ctx context.Context, id uuid.UUID) (bool, error) {
	var retired bool
	err := q.db.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM media_resource_lifecycle WHERE content_id = $1 AND retired_at IS NOT NULL
	)`, id).Scan(&retired)
	return retired, err
}

func (q *Queries) HasMediaUploadReference(ctx context.Context, prefix, absolutePrefix string) (bool, error) {
	var exists bool
	err := q.db.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM contents WHERE
			left(lower(replace(content, chr(92), '/')), length($1::text)) = lower($1::text)
			OR left(lower(replace(content, chr(92), '/')), length($2::text)) = lower($2::text)
	)`, prefix, absolutePrefix).Scan(&exists)
	return exists, err
}
