package page

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

func v2Querier() *fakeQuerier {
	return &fakeQuerier{courseHasPresFn: func(context.Context, uuid.UUID) (bool, error) { return true, nil }}
}

func TestLegacyMutationGuardPage(t *testing.T) {
	courseID := uuid.New()

	t.Run("create rejects a v2 course", func(t *testing.T) {
		q := v2Querier()
		_, err := newPageService(q, &fakeCourseLookup{}).Create(t.Context(), courseID, PageRequest{Title: "T"})
		if !errors.Is(err, errEditorDocumentRequired) {
			t.Fatalf("expected errEditorDocumentRequired, got %v", err)
		}
		if q.bumpCourseRevCalls != 0 {
			t.Fatalf("v2 course must not bump revision")
		}
	})

	t.Run("create bumps revision for a legacy course", func(t *testing.T) {
		q := &fakeQuerier{}
		if _, err := newPageService(q, &fakeCourseLookup{}).Create(t.Context(), courseID, PageRequest{Title: "T"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if q.bumpCourseRevCalls != 1 {
			t.Fatalf("legacy create must bump revision once, got %d", q.bumpCourseRevCalls)
		}
	})

	t.Run("delete rejects a v2 course", func(t *testing.T) {
		q := v2Querier()
		q.getPageByIDFn = func(_ context.Context, id uuid.UUID) (Page, error) {
			return Page{ID: id, CourseID: courseID}, nil
		}
		err := newPageService(q, &fakeCourseLookup{}).Delete(t.Context(), uuid.New())
		if !errors.Is(err, errEditorDocumentRequired) {
			t.Fatalf("expected errEditorDocumentRequired, got %v", err)
		}
	})
}

func TestLegacyMutationGuardBlock(t *testing.T) {
	courseID := uuid.New()
	q := v2Querier()
	q.getPageByIDFn = func(_ context.Context, id uuid.UUID) (Page, error) {
		return Page{ID: id, CourseID: courseID}, nil
	}
	bs := newBlockService(q, q, &fakeContentLookup{}, &fakeQuestionLookup{})

	_, err := bs.Create(t.Context(), uuid.New(), BlockRequest{Type: BlockTypeText, ResourceID: uuid.New(), DisplayOrder: 0})
	if !errors.Is(err, errEditorDocumentRequired) {
		t.Fatalf("expected errEditorDocumentRequired, got %v", err)
	}
	if q.bumpCourseRevCalls != 0 {
		t.Fatalf("v2 course must not bump revision")
	}
}
