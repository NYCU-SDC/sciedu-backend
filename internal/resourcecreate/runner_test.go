package resourcecreate

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"sciedu-backend/internal/auth"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

type replayTestDB struct {
	mu      sync.Mutex
	locks   map[int64]bool
	records map[Scope]FindCreationReplayRow
	saveErr error
}

type replayTestTx struct {
	pgx.Tx
	db     *replayTestDB
	lock   *int64
	scope  Scope
	record *FindCreationReplayRow
}

func newReplayTestRunner() (*Runner, *replayTestDB) {
	db := &replayTestDB{locks: make(map[int64]bool), records: make(map[Scope]FindCreationReplayRow)}
	return NewRunner(db), db
}

func (db *replayTestDB) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	return &replayTestTx{db: db}, nil
}

type replayTestRow func(...any) error

func (row replayTestRow) Scan(dest ...any) error { return row(dest...) }

func (tx *replayTestTx) QueryRow(_ context.Context, query string, args ...any) pgx.Row {
	return replayTestRow(func(dest ...any) error {
		tx.db.mu.Lock()
		defer tx.db.mu.Unlock()
		switch {
		case strings.Contains(query, "pg_try_advisory_xact_lock"):
			key := args[0].(int64)
			*dest[0].(*bool) = !tx.db.locks[key]
			if !tx.db.locks[key] {
				tx.db.locks[key] = true
				tx.lock = &key
			}
		case strings.Contains(query, "FROM resource_creation_replays"):
			scope := Scope{Actor: args[0].(uuid.UUID), Method: args[1].(string), Path: args[2].(string), Key: args[3].(uuid.UUID)}
			row, ok := tx.db.records[scope]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(*[]byte) = row.RequestHash
			*dest[1].(*int32) = row.ResponseStatus
			*dest[2].(*[]byte) = row.ResponseBody
		default:
			return errors.New("unexpected replay query")
		}
		return nil
	})
}

func (tx *replayTestTx) Exec(_ context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	if !strings.Contains(query, "INSERT INTO resource_creation_replays") {
		return pgconn.CommandTag{}, errors.New("unexpected replay write")
	}
	if tx.db.saveErr != nil {
		return pgconn.CommandTag{}, tx.db.saveErr
	}
	tx.scope = Scope{Actor: args[0].(uuid.UUID), Method: args[1].(string), Path: args[2].(string), Key: args[3].(uuid.UUID)}
	tx.record = &FindCreationReplayRow{RequestHash: args[4].([]byte), ResponseStatus: args[5].(int32), ResponseBody: args[6].([]byte)}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (tx *replayTestTx) Commit(context.Context) error {
	tx.db.mu.Lock()
	defer tx.db.mu.Unlock()
	tx.db.records[tx.scope] = *tx.record
	delete(tx.db.locks, *tx.lock)
	tx.lock = nil
	return nil
}

func (tx *replayTestTx) Rollback(context.Context) error {
	tx.db.mu.Lock()
	defer tx.db.mu.Unlock()
	if tx.lock != nil {
		delete(tx.db.locks, *tx.lock)
	}
	return nil
}

func TestRunnerReplayAndScope(t *testing.T) {
	runner, _ := newReplayTestRunner()
	scope := Scope{Actor: uuid.New(), Method: http.MethodPost, Path: "/api/content/text", Key: uuid.New()}
	calls := 0
	create := func(pgx.Tx) (Response, error) {
		calls++
		return Created(struct{ ID uuid.UUID }{uuid.New()})
	}
	first, err := runner.Run(t.Context(), scope, "hello", create)
	require.NoError(t, err)
	replay, err := runner.Run(t.Context(), scope, "hello", create)
	require.NoError(t, err)
	require.Equal(t, int32(http.StatusCreated), replay.Status)
	require.Equal(t, first.Body, replay.Body)
	_, err = runner.Run(t.Context(), scope, "different", create)
	require.ErrorIs(t, err, errKeyReused)
	require.Equal(t, 1, calls)
	require.Equal(t, "urn:sciedu:problem:IDEMPOTENCY_KEY_REUSED", Problem(err).Type)

	for _, independent := range []Scope{
		{uuid.New(), scope.Method, scope.Path, scope.Key},
		{scope.Actor, scope.Method, "/api/questions", scope.Key},
		{scope.Actor, http.MethodPut, scope.Path, scope.Key},
	} {
		got, err := runner.Run(t.Context(), independent, "hello", create)
		require.NoError(t, err)
		require.NotEqual(t, first.Body, got.Body)
	}
	require.Equal(t, 4, calls)
}

func TestRunnerConcurrentRequest(t *testing.T) {
	runner, _ := newReplayTestRunner()
	scope := Scope{Actor: uuid.New(), Method: http.MethodPost, Path: "/api/questions", Key: uuid.New()}
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	go func() {
		_, err := runner.Run(t.Context(), scope, "question", func(pgx.Tx) (Response, error) {
			close(entered)
			<-release
			return Created("original")
		})
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("first request failed before creation: %v", err)
	}
	_, err := runner.Run(t.Context(), scope, "question", func(pgx.Tx) (Response, error) {
		t.Fatal("concurrent request entered create")
		return Response{}, nil
	})
	require.ErrorIs(t, err, errInProgress)
	require.Equal(t, "urn:sciedu:problem:REQUEST_IN_PROGRESS", Problem(err).Type)
	unblock()
	require.NoError(t, <-done)
}

func TestRunnerFailedWriteCanRetry(t *testing.T) {
	runner, db := newReplayTestRunner()
	scope := Scope{Actor: uuid.New(), Method: http.MethodPost, Path: "/api/questions", Key: uuid.New()}
	failure := errors.New("write failed")
	_, err := runner.Run(t.Context(), scope, "question", func(pgx.Tx) (Response, error) {
		return Response{}, failure
	})
	require.ErrorIs(t, err, failure)
	require.Empty(t, db.records)
	db.saveErr = failure
	create := func(pgx.Tx) (Response, error) { return Created("original") }
	_, err = runner.Run(t.Context(), scope, "question", create)
	require.ErrorIs(t, err, failure)
	require.Empty(t, db.records)
	db.saveErr = nil
	response, err := runner.Run(t.Context(), scope, "question", create)
	require.NoError(t, err)
	require.JSONEq(t, `"original"`, string(response.Body))
	require.Len(t, db.records, 1)
}

func TestScopeFromRequest(t *testing.T) {
	actor, key := uuid.New(), uuid.New()
	for _, tt := range []struct {
		name  string
		keys  []string
		valid bool
	}{
		{name: "missing"},
		{name: "malformed", keys: []string{"bad"}},
		{name: "multiple", keys: []string{key.String(), key.String()}},
		{name: "valid", keys: []string{key.String()}, valid: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/questions?unused=1", nil)
			req = req.WithContext(auth.ContextWithUserID(req.Context(), actor))
			req.Header["Idempotency-Key"] = tt.keys
			got, err := ScopeFromRequest(req)
			if !tt.valid {
				require.ErrorIs(t, err, errInvalidKey)
				require.Equal(t, http.StatusBadRequest, Problem(err).Status)
				return
			}
			require.NoError(t, err)
			require.Equal(t, Scope{actor, http.MethodPost, "/api/questions", key}, got)
		})
	}
}
