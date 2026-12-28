//go:build integration

package materials

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type saveFixture struct {
	actorID    uuid.UUID
	courseID   uuid.UUID
	pageID     uuid.UUID
	textBlock  uuid.UUID
	qBlock     uuid.UUID
	textRes    uuid.UUID
	questionID uuid.UUID
	rgNode     uuid.UUID
	textNode   uuid.UUID
	qNode      uuid.UUID
}

func seedSaveFixture(t *testing.T, pool *pgxpool.Pool) saveFixture {
	t.Helper()
	ctx := t.Context()
	suffix := uuid.NewString()
	f := saveFixture{
		pageID:    uuid.New(),
		textBlock: uuid.New(),
		qBlock:    uuid.New(),
		rgNode:    uuid.New(),
		textNode:  uuid.New(),
		qNode:     uuid.New(),
	}

	require.NoError(t, pool.QueryRow(ctx,
		"INSERT INTO users (name, email, roles) VALUES ($1, $2, ARRAY['EXPERIMENTER']::user_role[]) RETURNING id",
		"save-actor-"+suffix, "save-"+suffix+"@example.com").Scan(&f.actorID), "seed actor")

	// A legacy (presentation NULL) course; save turns it into native v2.
	require.NoError(t, pool.QueryRow(ctx,
		"INSERT INTO courses (code, title) VALUES ($1, $2) RETURNING id",
		"save-"+suffix, "Save Course").Scan(&f.courseID), "seed course")

	require.NoError(t, pool.QueryRow(ctx,
		"INSERT INTO contents (type, content, creator_id) VALUES ('TEXT', $1, $2) RETURNING id",
		"body text", f.actorID).Scan(&f.textRes), "seed content")
	require.NoError(t, pool.QueryRow(ctx,
		"INSERT INTO questions (content, type) VALUES ($1, 'TEXT') RETURNING id",
		"a question").Scan(&f.questionID), "seed question")

	t.Cleanup(func() {
		c := context.Background()
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM idempotency_records WHERE actor_id = $1", f.actorID)
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM page_blocks WHERE page_id IN (SELECT id FROM pages WHERE course_id = $1)", f.courseID)
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM pages WHERE course_id = $1", f.courseID)
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM courses WHERE id = $1", f.courseID)
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM contents WHERE id = $1", f.textRes)
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM questions WHERE id = $1", f.questionID)
		//nolint:errcheck
		pool.Exec(c, "DELETE FROM users WHERE id = $1", f.actorID)
	})
	return f
}

func (f saveFixture) body(expectedRevision int64) string {
	return fmt.Sprintf(`{
	  "expectedRevision": %d,
	  "document": {
	    "schemaVersion": 2,
	    "code": "save-%s",
	    "title": "Saved",
	    "presentation": {"version":2,"profile":"general","navigation":"stepper","chatAppearance":null},
	    "pages": [{
	      "id": %q,
	      "title": "Page 1",
	      "blocks": [
	        {"id": %q, "type": "TEXT", "resourceId": %q, "required": false},
	        {"id": %q, "type": "QUESTION", "resourceId": %q, "required": true}
	      ],
	      "presentation": {
	        "version": 2, "stage":null, "notice":null, "mentalSet":null, "chatEnabled":false, "chatOverride":null, "contextTextIds": [],
	        "layout": {"reading":"stacked","questions":"column"},
	        "nodes": [
	          {"id": %q, "kind":"reading-group","children":[{"id":%q,"kind":"text","blockId":%q,"format":"markdown"}]},
	          {"id": %q, "kind":"question","blockId":%q,"label":"Q","input":{"kind":"text"}}
	        ]
	      }
	    }]
	  }
	}`, expectedRevision, f.courseID.String()[:8],
		f.pageID, f.textBlock, f.textRes, f.qBlock, f.questionID,
		f.rgNode, f.textNode, f.textBlock, f.qNode, f.qBlock)
}

func (f saveFixture) saveInput(t *testing.T, raw string, key uuid.UUID) SaveInput {
	t.Helper()
	var req saveRequest
	require.NoError(t, json.Unmarshal([]byte(raw), &req))
	return SaveInput{
		CourseID:       f.courseID,
		ActorID:        f.actorID,
		Method:         "PUT",
		Path:           "/api/courses/" + f.courseID.String() + "/editor",
		IdempotencyKey: key,
		RawBody:        []byte(raw),
		Request:        req,
	}
}

func TestServiceSaveDocumentRoundTrip(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	f := seedSaveFixture(t, pool)
	service := NewService(NewStore(pool), nil)
	key := uuid.New()

	raw := f.body(1)
	res, err := service.SaveDocument(t.Context(), f.saveInput(t, raw, key))
	require.NoError(t, err)
	assert.Equal(t, 200, res.Status)

	// Read back: revision advanced to 2, native v2, two blocks.
	doc, err := service.ReadDocument(t.Context(), f.courseID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), doc.Revision)
	require.Len(t, doc.Pages, 1)
	require.Len(t, doc.Pages[0].Blocks, 2)

	// Same key + same body replays the original 200 body even though the
	// revision has moved on.
	replay, err := service.SaveDocument(t.Context(), f.saveInput(t, raw, key))
	require.NoError(t, err)
	assert.Equal(t, res.Body, replay.Body)
}

func TestServiceSaveDocumentRevisionConflict(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	f := seedSaveFixture(t, pool)
	service := NewService(NewStore(pool), nil)

	// expectedRevision 99 never matches the fresh course at revision 1.
	raw := f.body(99)
	_, err := service.SaveDocument(t.Context(), f.saveInput(t, raw, uuid.New()))
	assert.ErrorIs(t, err, ErrRevisionConflict)
}

func (f saveFixture) emptyBody(expectedRevision int64) string {
	return fmt.Sprintf(`{"expectedRevision":%d,"document":{"schemaVersion":2,"code":"save-%s","title":"Saved","presentation":{"version":2,"profile":"general","navigation":"stepper","chatAppearance":null},"pages":[]}}`,
		expectedRevision, f.courseID.String()[:8])
}

func TestServiceSaveDocumentRejectsDeletedIDReuse(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	f := seedSaveFixture(t, pool)
	service := NewService(NewStore(pool), nil)

	// Save the page (rev 1 -> 2).
	_, err := service.SaveDocument(t.Context(), f.saveInput(t, f.body(1), uuid.New()))
	require.NoError(t, err)

	// Save an empty document (rev 2 -> 3): the page and its blocks are retired.
	_, err = service.SaveDocument(t.Context(), f.saveInput(t, f.emptyBody(2), uuid.New()))
	require.NoError(t, err)

	// Re-introducing the retired page id is rejected.
	_, err = service.SaveDocument(t.Context(), f.saveInput(t, f.body(3), uuid.New()))
	assert.ErrorIs(t, err, ErrInvalidInput)
}

func TestServiceSaveDocumentKeyReused(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	f := seedSaveFixture(t, pool)
	service := NewService(NewStore(pool), nil)
	key := uuid.New()

	_, err := service.SaveDocument(t.Context(), f.saveInput(t, f.body(1), key))
	require.NoError(t, err)

	// Same key, different body (expectedRevision differs) is a reuse conflict.
	_, err = service.SaveDocument(t.Context(), f.saveInput(t, f.body(2), key))
	assert.ErrorIs(t, err, ErrIdempotencyKeyReused)
}

func TestDocumentIdentityOwnership(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	svc := NewService(NewStore(pool), nil)
	f := seedSaveFixture(t, pool)
	other := seedSaveFixture(t, pool)
	save := func(f saveFixture, rev int64) error {
		_, err := svc.SaveDocument(t.Context(), f.saveInput(t, f.body(rev), uuid.New()))
		return err
	}
	require.NoError(t, save(f, 1))
	stolen := other
	stolen.textNode = f.textNode
	require.ErrorIs(t, save(stolen, 1), ErrInvalidInput)
	require.NoError(t, save(other, 1))
	moved := f
	moved.pageID = uuid.New()
	moved.rgNode, moved.textNode, moved.qNode = uuid.New(), uuid.New(), uuid.New()
	require.ErrorIs(t, save(moved, 2), ErrInvalidInput)
	changed := f
	changed.textNode = uuid.New()
	require.NoError(t, save(changed, 2))
	require.ErrorIs(t, save(f, 3), ErrInvalidInput)
	current, err := svc.ReadDocument(t.Context(), f.courseID)
	require.NoError(t, err)
	require.EqualValues(t, 3, current.Revision)
	require.Contains(t, string(current.Pages[0].Presentation), changed.textNode.String())
}

func TestConcurrentCrossCourseIdentity(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	svc := NewService(NewStore(pool), nil)
	for _, kind := range []string{"page", "block", "node"} {
		t.Run(kind, func(t *testing.T) {
			a, b := seedSaveFixture(t, pool), seedSaveFixture(t, pool)
			switch kind {
			case "page":
				b.pageID = a.pageID
			case "block":
				b.textBlock = a.textBlock
			case "node":
				b.textNode = a.textNode
			}
			start := make(chan struct{})
			results := make(chan error, 2)
			inputs := []SaveInput{a.saveInput(t, a.body(1), uuid.New()), b.saveInput(t, b.body(1), uuid.New())}
			for _, input := range inputs {
				go func() { <-start; _, err := svc.SaveDocument(t.Context(), input); results <- err }()
			}
			close(start)
			first, second := <-results, <-results
			if first != nil {
				first, second = second, first
			}
			require.NoError(t, first)
			require.ErrorIs(t, second, ErrInvalidInput)
			var revisions []int64
			for _, f := range []saveFixture{a, b} {
				doc, err := svc.ReadDocument(t.Context(), f.courseID)
				require.NoError(t, err)
				revisions = append(revisions, doc.Revision)
				if doc.Revision == 1 {
					require.Empty(t, doc.Pages)
					continue
				}
				require.Len(t, doc.Pages, 1)
				require.Equal(t, f.textRes, doc.Pages[0].Blocks[0].ResourceID)
			}
			require.ElementsMatch(t, []int64{1, 2}, revisions)
		})
	}
}
