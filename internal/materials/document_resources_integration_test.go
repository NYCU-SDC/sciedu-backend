//go:build integration

package materials

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sciedu-backend/internal/content"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestDocumentContextLifecycle(t *testing.T) {
	ctx := t.Context()
	pool := newMaterialsIntegrationPool(t)
	f := seedSaveFixture(t, pool)
	svc := NewService(NewStore(pool), nil)
	q := content.New(pool)
	resources := content.NewService(q, nil).WithResourceLifecycle(content.NewResourceLifecycle(pool, q, content.DocumentReferences{}))
	id := uuid.New()
	_, err := pool.Exec(ctx, "INSERT INTO contents(id,type,content,creator_id) VALUES ($1,'TEXT','context only',$2)", id, f.actorID)
	require.NoError(t, err)
	body := func(rev int64) string {
		return strings.Replace(f.body(rev), `"contextTextIds": []`, fmt.Sprintf(`"contextTextIds": ["%s"]`, id), 1)
	}
	_, err = svc.SaveDocument(ctx, f.saveInput(t, body(1), uuid.New()))
	require.NoError(t, err)
	doc, err := svc.ReadDocument(ctx, f.courseID)
	require.NoError(t, err)
	require.Len(t, doc.Resources.Texts, 2)
	require.Error(t, resources.DeleteContent(ctx, id))
	in, _ := copyInput(t, f, f.actorID, "copy-"+uuid.NewString()[:8], uuid.New())
	result, err := svc.CopyDocument(ctx, in)
	require.NoError(t, err)
	var copyDoc EditorDocument
	require.NoError(t, json.Unmarshal(result.Body, &copyDoc))
	_, err = svc.SaveDocument(ctx, f.saveInput(t, f.body(2), uuid.New()))
	require.NoError(t, err)
	require.Error(t, resources.DeleteContent(ctx, id), "copy still references context")
	_, err = pool.Exec(ctx, "DELETE FROM pages WHERE course_id=$1", copyDoc.ID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "DELETE FROM courses WHERE id=$1", copyDoc.ID)
	require.NoError(t, err)
	var orphan bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT retired_at IS NULL FROM media_resource_lifecycle WHERE content_id=$1", id).Scan(&orphan))
	require.True(t, orphan)
	require.NoError(t, resources.DeleteContent(ctx, id))
	_, err = svc.SaveDocument(ctx, f.saveInput(t, body(3), uuid.New()))
	require.ErrorIs(t, err, ErrInvalidReference)
	doc, err = svc.ReadDocument(ctx, f.courseID)
	require.NoError(t, err)
	require.EqualValues(t, 3, doc.Revision)
	require.Len(t, doc.Resources.Texts, 1)
}

func TestEditorMediaMetadata(t *testing.T) {
	for _, image := range []bool{false, true} {
		t.Run(fmt.Sprintf("image=%t", image), func(t *testing.T) {
			ctx := t.Context()
			pool := newMaterialsIntegrationPool(t)
			f := seedEditorFixture(t, pool)
			id := uuid.New()
			path := filepath.Join(t.TempDir(), "private.bin")
			require.NoError(t, os.WriteFile(path, []byte("abc"), 0600))
			_, err := pool.Exec(ctx, "INSERT INTO contents(id,type,content) VALUES ($1,'MEDIA',$2)", id, path)
			require.NoError(t, err)
			if image {
				_, err = pool.Exec(ctx, "INSERT INTO material_images VALUES ($1,'image/png',1024,800,600,repeat('a',64))", id)
				require.NoError(t, err)
			}
			_, err = pool.Exec(ctx, "INSERT INTO page_blocks(page_id,content_id,display_order,required) VALUES ($1,$2,2,false),($1,$2,3,false)", f.pageID, id)
			require.NoError(t, err)
			doc, err := NewService(NewStore(pool), nil).ReadDocument(ctx, f.courseID)
			require.NoError(t, err)
			require.Len(t, doc.Resources.Media, 1)
			m := doc.Resources.Media[0]
			require.Equal(t, mediaURLPrefix+id.String(), m.URL)
			data, err := json.Marshal(doc)
			require.NoError(t, err)
			require.NotContains(t, string(data), path)
			if image {
				require.Equal(t, "image/png", m.MIMEType)
				require.EqualValues(t, 1024, m.SizeBytes)
				require.EqualValues(t, 800, m.Width)
				require.EqualValues(t, 600, m.Height)
				require.Equal(t, strings.Repeat("a", 64), m.SHA256)
			} else {
				require.Equal(t, "application/octet-stream", m.MIMEType)
				require.EqualValues(t, 3, m.SizeBytes)
				require.NotContains(t, string(data), `"width":`)
			}
		})
	}
}

func TestDocumentResourceGuards(t *testing.T) {
	ctx := t.Context()
	pool := newMaterialsIntegrationPool(t)
	f := seedSaveFixture(t, pool)
	svc := NewService(NewStore(pool), nil)
	other := seedMaterialsFixture(t, pool)
	in := f.saveInput(t, f.body(1), uuid.New())
	in.ActorID = other.actorID
	_, err := svc.SaveDocument(ctx, in)
	require.ErrorIs(t, err, ErrInvalidReference)
	in.ActorID = f.actorID
	original, err := svc.SaveDocument(ctx, in)
	require.NoError(t, err)
	for _, state := range []string{"USED", "UNKNOWN"} {
		_, err = pool.Exec(ctx, "UPDATE course_resource_state SET usage_state=$1 WHERE course_id=$2", state, f.courseID)
		require.NoError(t, err)
		_, err = svc.SaveDocument(ctx, f.saveInput(t, f.body(2), uuid.New()))
		require.ErrorIs(t, err, ErrCourseNotEditable)
		doc, err := svc.ReadDocument(ctx, f.courseID)
		require.NoError(t, err)
		require.False(t, doc.Editable)
		require.EqualValues(t, 2, doc.Revision)
		replay, err := svc.SaveDocument(ctx, in)
		require.NoError(t, err)
		require.Equal(t, original.Body, replay.Body)
	}
}

func TestEditorRejectsMismatchedQuestionBeforeCommit(t *testing.T) {
	pool := newMaterialsIntegrationPool(t)
	f := seedSaveFixture(t, pool)
	svc := NewService(NewStore(pool), nil)
	key := uuid.New()
	body := strings.Replace(f.body(1), `"input":{"kind":"text"}`, `"input":{"kind":"choice"}`, 1)
	_, err := svc.SaveDocument(t.Context(), f.saveInput(t, body, key))
	require.ErrorIs(t, err, ErrInvalidInputType)
	_, err = svc.SaveDocument(t.Context(), f.saveInput(t, f.body(1), key))
	require.NoError(t, err)
}
