package resourcecreate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var (
	errKeyReused      = errors.New("idempotency key was already used for a different request")
	errInProgress     = errors.New("request with this idempotency key is in progress")
	errAcquireTimeout = errors.New("upload database is busy; retry shortly")
)

type Scope struct {
	Actor  uuid.UUID
	Method string
	Path   string
	Key    uuid.UUID
}

type Response struct {
	Status int32
	Body   []byte
}

// ErrCommitOutcomeUnknown marks a commit error that may have occurred after
// PostgreSQL committed. Callers with external side effects must keep them.
var ErrCommitOutcomeUnknown = errors.New("resource creation commit outcome is unknown")

type beginner interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

type Runner struct {
	db           beginner
	beginTimeout time.Duration
}

func NewRunner(db beginner) *Runner {
	return &Runner{db: db}
}

func NewUploadRunner(db beginner) *Runner {
	return &Runner{db: db, beginTimeout: 2 * time.Second}
}

// Run stores the successful response in the same transaction as create.
// The transaction-scoped try-lock releases on rollback, commit, or connection loss.
func (r *Runner) Run(ctx context.Context, scope Scope, payload any, create func(pgx.Tx) (Response, error)) (Response, error) {
	return r.RunPrepared(ctx, scope, func(pgx.Tx) (any, error) { return payload, nil }, create)
}

// RunPrepared lets uploads spool and hash their input under transaction locks
// and defer expensive validation of a new resource until after replay lookup.
func (r *Runner) RunPrepared(ctx context.Context, scope Scope, prepare func(pgx.Tx) (any, error), create func(pgx.Tx) (Response, error)) (Response, error) {
	// Length-delimited JSON fields avoid ambiguous concatenation. A collision
	// on this 64-bit lock can cause contention, but never aliases replay rows.
	scopeBytes, err := json.Marshal(scope)
	if err != nil {
		return Response{}, fmt.Errorf("encode resource creation scope: %w", err)
	}
	lockHash := sha256.Sum256(append([]byte("sciedu:resource-creation:"), scopeBytes...))

	beginCtx := ctx
	cancel := func() {}
	if r.beginTimeout > 0 {
		beginCtx, cancel = context.WithTimeout(ctx, r.beginTimeout)
	}
	tx, err := r.db.BeginTx(beginCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	timedOut := errors.Is(beginCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()
	if err != nil {
		if timedOut {
			return Response{}, fmt.Errorf("%w: %w", errAcquireTimeout, err)
		}
		return Response{}, fmt.Errorf("begin resource creation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := New(tx)
	locked, err := q.TryLockCreation(ctx, int64(binary.BigEndian.Uint64(lockHash[:8])))
	if err != nil {
		return Response{}, fmt.Errorf("lock resource creation: %w", err)
	}
	if !locked {
		return Response{}, errInProgress
	}

	payload, err := prepare(tx)
	if err != nil {
		return Response{}, err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return Response{}, fmt.Errorf("encode resource creation payload: %w", err)
	}
	requestHash := sha256.Sum256(body)

	// Replay retained outcomes even after their minimum retention window. A
	// retained row is a known outcome and must never be overwritten by retry.
	saved, err := q.FindCreationReplay(ctx, FindCreationReplayParams{
		ActorID: scope.Actor, Method: scope.Method, ResourcePath: scope.Path, IdempotencyKey: scope.Key,
	})
	if err == nil {
		if !bytes.Equal(saved.RequestHash, requestHash[:]) {
			return Response{}, errKeyReused
		}
		return Response{Status: saved.ResponseStatus, Body: saved.ResponseBody}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Response{}, fmt.Errorf("read resource creation replay: %w", err)
	}

	response, err := create(tx)
	if err != nil {
		return Response{}, err
	}
	if err := q.SaveCreationReplay(ctx, SaveCreationReplayParams{
		ActorID: scope.Actor, Method: scope.Method, ResourcePath: scope.Path, IdempotencyKey: scope.Key,
		RequestHash: requestHash[:], ResponseStatus: response.Status, ResponseBody: response.Body,
	}); err != nil {
		return Response{}, fmt.Errorf("save resource creation replay: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		if errors.Is(err, pgx.ErrTxCommitRollback) {
			return Response{}, fmt.Errorf("commit resource creation: %w", err)
		}
		return Response{}, fmt.Errorf("%w: %w", ErrCommitOutcomeUnknown, err)
	}
	return response, nil
}
