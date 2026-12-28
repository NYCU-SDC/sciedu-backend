package content

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"sciedu-backend/internal/auth"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

type lifecycleFixture struct {
	r                   lifecycleResource
	block, deleted      bool
	context, operations ReferenceState
	checkErr, deleteErr error
	transactions        int
	beforeTx            func(int)
}

func (*lifecycleFixture) checkManagedMedia(context.Context, lifecycleResource, bool) error {
	return errAmbiguousManagedMedia
}

func (f *lifecycleFixture) withinLifecycleTx(_ context.Context, run func(lifecycleTx) error) error {
	f.transactions++
	if f.beforeTx != nil {
		f.beforeTx(f.transactions)
	}
	previous := f.r
	if err := run(f); err != nil {
		f.r = previous
		return err
	}
	return nil
}
func (f *lifecycleFixture) orphanCandidates(_ context.Context, cutoff time.Time, _ uuid.UUID, limit int) ([]uuid.UUID, error) {
	if !f.deleted && !f.r.orphaned.IsZero() && !f.r.orphaned.After(cutoff) && limit > 0 {
		return []uuid.UUID{f.r.id}, nil
	}
	return nil, nil
}
func (f *lifecycleFixture) lockResource(context.Context, uuid.UUID) (lifecycleResource, error) {
	if f.deleted {
		return lifecycleResource{}, pgx.ErrNoRows
	}
	return f.r, nil
}
func (f *lifecycleFixture) pageBlockReferences(context.Context, uuid.UUID) (bool, error) {
	return f.block, nil
}
func (f *lifecycleFixture) contextReferences(context.Context, uuid.UUID) (ReferenceState, error) {
	return f.context, f.checkErr
}
func (f *lifecycleFixture) unfinishedOperations(context.Context, uuid.UUID) (ReferenceState, error) {
	return f.operations, f.checkErr
}
func (f *lifecycleFixture) markOrphan(_ context.Context, _ uuid.UUID, now time.Time) error {
	if f.r.orphaned.IsZero() {
		f.r.orphaned = now
	}
	return nil
}
func (f *lifecycleFixture) clearOrphan(context.Context, uuid.UUID) error {
	f.r.orphaned = time.Time{}
	return nil
}
func (f *lifecycleFixture) markRetired(ctx context.Context, id uuid.UUID, now time.Time) error {
	f.r.retired = now
	return f.markOrphan(ctx, id, now)
}
func (f *lifecycleFixture) deleteResource(context.Context, uuid.UUID) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deleted = true
	return nil
}

func TestTextRetirementEligibility(t *testing.T) {
	unavailable := errors.New("reference source unavailable")
	for _, tt := range []struct {
		name, want          string
		block               bool
		context, operations ReferenceState
		checkErr            error
	}{
		{"unattached", "retired", false, ReferencesAbsent, ReferencesAbsent, nil},
		{"PageBlock", "referenced", true, ReferencesAbsent, ReferencesAbsent, nil},
		{"context", "referenced", false, ReferencesPresent, ReferencesAbsent, nil},
		{"unfinished operation", "pending", false, ReferencesAbsent, ReferencesPresent, nil},
		{"missing context", "unverified", false, ReferencesUnknown, ReferencesAbsent, nil},
		{"missing operation check", "unverified", false, ReferencesAbsent, ReferencesUnknown, nil},
		{"failed check", "unverified", false, ReferencesAbsent, ReferencesAbsent, unavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			r := lifecycleResource{id: uuid.New(), kind: "TEXT"}
			f := &lifecycleFixture{r: r, block: tt.block, context: tt.context, operations: tt.operations, checkErr: tt.checkErr}
			l := ResourceLifecycle{store: f}
			result, err := l.retireResource(t.Context(), r.id, now)
			require.ErrorIs(t, err, tt.checkErr)
			require.Equal(t, tt.want, result)
			if tt.want == "retired" {
				require.Equal(t, now, f.r.retired)
				require.Equal(t, now, f.r.orphaned)
			} else {
				require.Equal(t, r, f.r)
			}
		})
	}
}

func TestTextDetachmentClock(t *testing.T) {
	now := time.Now()
	id := uuid.New()
	f := &lifecycleFixture{r: lifecycleResource{id: id, kind: "TEXT"}, context: ReferencesAbsent}
	record := func(at time.Time) {
		t.Helper()
		require.NoError(t, recordTextReferenceChange(t.Context(), f, id, at))
	}
	record(now)
	record(now.Add(time.Hour))
	require.Equal(t, now, f.r.orphaned)
	f.context = ReferencesPresent
	record(now.Add(2 * time.Hour))
	require.True(t, f.r.orphaned.IsZero())
	f.context = ReferencesAbsent
	again := now.Add(3 * time.Hour)
	record(again)
	require.Equal(t, again, f.r.orphaned)
}

func TestTextRetirementHTTP(t *testing.T) {
	for _, tt := range []struct {
		name  string
		state ReferenceState
		wire  bool
		code  int
	}{
		{"no adapter", ReferencesAbsent, false, http.StatusConflict},
		{"unknown context", ReferencesUnknown, true, http.StatusConflict},
		{"referenced", ReferencesPresent, true, http.StatusConflict},
		{"eligible", ReferencesAbsent, true, http.StatusNoContent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			id := uuid.New()
			f := &lifecycleFixture{r: lifecycleResource{id: id, kind: "TEXT"}, context: tt.state, operations: ReferencesAbsent}
			svc := NewService(&fakeMediaQuerier{}, nil)
			if tt.wire {
				svc.WithResourceLifecycle(&ResourceLifecycle{store: f})
			}
			mux := http.NewServeMux()
			NewHandler(svc, nil).RegisterRoutes(mux, nil, auth.NewAuthorizer(contentRoleQuerier{auth.ADMIN}, nil))
			request := httptest.NewRequest(http.MethodDelete, "/api/content/"+id.String(), nil)
			request = request.WithContext(auth.ContextWithUserID(request.Context(), uuid.New()))
			res := httptest.NewRecorder()
			mux.ServeHTTP(res, request)
			require.Equal(t, tt.code, res.Code, res.Body.String())
			require.Equal(t, tt.code == http.StatusNoContent, !f.r.retired.IsZero())
			require.Equal(t, tt.code == http.StatusNoContent, !f.r.orphaned.IsZero())
		})
	}
}

func TestOrphanCollectionRechecksAndRetries(t *testing.T) {
	now := time.Now()
	for _, tt := range []struct {
		name   string
		age    time.Duration
		change func(*lifecycleFixture, int)
		want   bool
	}{
		{"before threshold", orphanRetention - time.Nanosecond, nil, false},
		{"at threshold", orphanRetention, nil, true},
		{"after threshold", orphanRetention + time.Nanosecond, nil, true},
		{"PageBlock appeared", orphanRetention, func(f *lifecycleFixture, _ int) { f.block = true }, false},
		{"context appeared", orphanRetention, func(f *lifecycleFixture, _ int) { f.r.kind = "TEXT"; f.context = ReferencesPresent }, false},
		{"unfinished operation", orphanRetention, func(f *lifecycleFixture, _ int) { f.operations = ReferencesPresent }, false},
		{"unknown operations", orphanRetention, func(f *lifecycleFixture, _ int) { f.operations = ReferencesUnknown }, false},
		{"reattached before lock", orphanRetention, func(f *lifecycleFixture, _ int) { f.r.orphaned = time.Time{} }, false},
		{"operation started before cleanup", orphanRetention, func(f *lifecycleFixture, tx int) {
			if tx == 2 {
				f.operations = ReferencesPresent
			}
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &lifecycleFixture{r: lifecycleResource{id: uuid.New(), kind: "MEDIA", orphaned: now.Add(-tt.age)}, operations: ReferencesAbsent}
			if tt.change != nil {
				f.beforeTx = func(tx int) { tt.change(f, tx) }
			}
			cleaned := false
			l := ResourceLifecycle{store: f}
			_, err := l.collectOrphans(t.Context(), now, uuid.Nil, func(context.Context, string) error { cleaned = true; return nil })
			require.NoError(t, err)
			require.Equal(t, tt.want, cleaned)
			require.Equal(t, tt.want, f.deleted)
		})
	}
	t.Run("dependency failure, storage failure and failed database delete", func(t *testing.T) {
		f := &lifecycleFixture{r: lifecycleResource{id: uuid.New(), kind: "MEDIA", orphaned: now.Add(-orphanRetention)}, operations: ReferencesAbsent}
		l := ResourceLifecycle{store: f}
		failure := errors.New("unavailable")
		f.checkErr = failure
		attempts := 0
		remove := func(context.Context, string) error {
			attempts++
			switch attempts {
			case 1:
				return failure
			case 2:
				return nil
			default:
				return fs.ErrNotExist
			}
		}
		collect := func() error {
			_, err := l.collectOrphans(t.Context(), now, uuid.Nil, remove)
			return err
		}
		require.ErrorIs(t, collect(), failure)
		require.Zero(t, attempts)
		require.True(t, f.r.retired.IsZero())
		f.checkErr = nil
		require.ErrorIs(t, collect(), failure)
		require.False(t, f.r.retired.IsZero())
		require.False(t, f.deleted)
		f.deleteErr = failure
		require.ErrorIs(t, collect(), failure)
		require.False(t, f.deleted)
		f.deleteErr = nil
		require.NoError(t, collect())
		require.True(t, f.deleted)
		require.NoError(t, collect())
		require.Equal(t, 3, attempts)
	})
}
