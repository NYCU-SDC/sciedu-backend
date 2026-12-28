package content

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

const orphanRetention = 168 * time.Hour
const orphanCollectionLimit = 100

type ReferenceState uint8

const (
	ReferencesUnknown ReferenceState = iota
	ReferencesAbsent
	ReferencesPresent
	referencePending
)

// LifecycleReferences reads current authoritative state using the supplied
// READ COMMITTED transaction, after the contents row has been locked FOR UPDATE.
// All context and operation writers must acquire that same lock before publishing
// or removing references and hold it through commit. Absent means the source
// was checked completely under that protocol.
type LifecycleReferences interface {
	ContextReferences(context.Context, pgx.Tx, uuid.UUID) (ReferenceState, error)
	UnfinishedOperations(context.Context, pgx.Tx, uuid.UUID) (ReferenceState, error)
}

type lifecycleResource struct {
	id                uuid.UUID
	kind, path        string
	legacy            bool
	orphaned, retired time.Time
}

type lifecycleTx interface {
	lockResource(context.Context, uuid.UUID) (lifecycleResource, error)
	pageBlockReferences(context.Context, uuid.UUID) (bool, error)
	contextReferences(context.Context, uuid.UUID) (ReferenceState, error)
	unfinishedOperations(context.Context, uuid.UUID) (ReferenceState, error)
	markOrphan(context.Context, uuid.UUID, time.Time) error
	clearOrphan(context.Context, uuid.UUID) error
	markRetired(context.Context, uuid.UUID, time.Time) error
	deleteResource(context.Context, uuid.UUID) error
	checkManagedMedia(context.Context, lifecycleResource, bool) error
}

type lifecycleStore interface {
	withinLifecycleTx(context.Context, func(lifecycleTx) error) error
	orphanCandidates(context.Context, time.Time, uuid.UUID, int) ([]uuid.UUID, error)
}

type ResourceLifecycle struct {
	store      lifecycleStore
	references LifecycleReferences
}

func NewResourceLifecycle(db uploadTransactions, q *Queries, references LifecycleReferences) *ResourceLifecycle {
	return &ResourceLifecycle{store: postgresLifecycleStore{db: db, q: q, references: references}, references: references}
}

func (s *Service) WithResourceLifecycle(lifecycle *ResourceLifecycle) *Service {
	s.lifecycle = lifecycle
	return s
}

func resourceReferences(ctx context.Context, tx lifecycleTx, r lifecycleResource, checkOperations bool) (ReferenceState, error) {
	blocks, err := tx.pageBlockReferences(ctx, r.id)
	if err != nil {
		return ReferencesUnknown, err
	}
	if blocks {
		return ReferencesPresent, nil
	}
	if r.kind == "TEXT" {
		state, err := tx.contextReferences(ctx, r.id)
		if err != nil || state != ReferencesAbsent {
			return state, err
		}
	}
	if checkOperations {
		state, err := tx.unfinishedOperations(ctx, r.id)
		if err == nil && state == ReferencesPresent {
			return referencePending, nil
		}
		return state, err
	}
	return ReferencesAbsent, nil
}

// Check references and mark retirement under the same row lock.
func (l *ResourceLifecycle) retireResource(ctx context.Context, id uuid.UUID, now time.Time) (string, error) {
	outcome := "unverified"
	err := l.store.withinLifecycleTx(ctx, func(tx lifecycleTx) error {
		r, err := tx.lockResource(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !r.retired.IsZero()) {
			outcome = "missing"
			return nil
		}
		if err != nil {
			return err
		}
		state, err := resourceReferences(ctx, tx, r, true)
		if err != nil {
			return err
		}
		switch state {
		case referencePending:
			outcome = "pending"
		case ReferencesPresent:
			outcome = "referenced"
		case ReferencesAbsent:
			if err := tx.markRetired(ctx, id, now); err != nil {
				return err
			}
			outcome = "retired"
		}
		return nil
	})
	return outcome, err
}

// RecordTextReferenceChange runs after a TEXT reference mutation, in the
// writer's transaction. The caller must lock contents FOR UPDATE before the
// mutation, and roll back on error. All TEXT writers must adopt this hook
// before wiring TEXT retirement or collection.
func (l *ResourceLifecycle) RecordTextReferenceChange(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	return recordTextReferenceChange(ctx, postgresLifecycleTx{tx, l.references}, id, time.Now())
}

func recordTextReferenceChange(ctx context.Context, tx lifecycleTx, id uuid.UUID, now time.Time) error {
	r, err := tx.lockResource(ctx, id)
	if err != nil {
		return err
	}
	if r.kind != "TEXT" || !r.retired.IsZero() {
		return errContentReferenced
	}
	state, err := resourceReferences(ctx, tx, r, false)
	if err != nil {
		return err
	}
	switch state {
	case ReferencesPresent:
		return tx.clearOrphan(ctx, id)
	case ReferencesAbsent:
		return tx.markOrphan(ctx, id, now)
	default:
		return errContentDeletionUnverified
	}
}

// collectOrphans processes one bounded batch.
// A nil removeMedia uses the transaction-bound managed remover. An override
// lets tests exercise storage failures while holding the same resource lock.
// Pass the returned cursor to the next batch. A zero cursor starts a new
// sweep so persistently blocked rows cannot starve later candidates.
func (l *ResourceLifecycle) collectOrphans(ctx context.Context, now time.Time, after uuid.UUID, removeMedia func(context.Context, string) error) (uuid.UUID, error) {
	cutoff := now.Add(-orphanRetention)
	ids, err := l.store.orphanCandidates(ctx, cutoff, after, orphanCollectionLimit)
	if err != nil {
		return after, err
	}
	var failures error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return after, errors.Join(failures, err)
		}
		if err := l.collectOrphan(ctx, id, now, cutoff, removeMedia); err != nil {
			failures = errors.Join(failures, fmt.Errorf("collect orphan %s: %w", id, err))
		}
		after = id
	}
	if len(ids) < orphanCollectionLimit {
		after = uuid.Nil
	}
	return after, failures
}

func (l *ResourceLifecycle) collectOrphan(ctx context.Context, id uuid.UUID, now, cutoff time.Time, removeMedia func(context.Context, string) error) error {
	// Commit logical retirement first. If storage cleanup succeeds but DB
	// deletion fails, the retained row is still invisible and retryable.
	eligible := false
	for _, cleanup := range []bool{false, true} {
		eligible = false
		err := l.store.withinLifecycleTx(ctx, func(tx lifecycleTx) error {
			r, err := tx.lockResource(ctx, id)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil || r.orphaned.IsZero() || r.orphaned.After(cutoff) {
				return err
			}
			state, err := resourceReferences(ctx, tx, r, true)
			if err != nil || state != ReferencesAbsent {
				return err
			}
			eligible = true
			if !cleanup {
				if r.kind == "MEDIA" && removeMedia == nil {
					if err := tx.checkManagedMedia(ctx, r, false); err != nil {
						return err
					}
				}
				if r.retired.IsZero() {
					return tx.markRetired(ctx, id, now)
				}
				return nil
			}
			if r.retired.IsZero() {
				return errContentDeletionUnverified
			}
			if r.kind == "MEDIA" {
				var err error
				if removeMedia == nil {
					err = tx.checkManagedMedia(ctx, r, true)
				} else {
					err = removeMedia(ctx, r.path)
					if errors.Is(err, fs.ErrNotExist) {
						err = nil
					}
				}
				if err != nil {
					return err
				}
			}
			return tx.deleteResource(ctx, id)
		})
		if err != nil || !eligible {
			return err
		}
	}
	return nil
}

// RunCollection bounds work per tick and resumes after the last examined ID.
func (l *ResourceLifecycle) RunCollection(ctx context.Context, logger *zap.Logger) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	var cursor uuid.UUID
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			next, err := l.collectOrphans(ctx, now, cursor, nil)
			cursor = next
			if err != nil && ctx.Err() == nil {
				logger.Warn("collect orphaned resources", zap.Error(err))
			}
		}
	}
}
