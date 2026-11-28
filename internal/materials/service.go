package materials

import "go.uber.org/zap"

// Service holds the business logic for the v2 course document: editor read/save
// (atomic document replace with optimistic revision + idempotency), copy into an
// independent draft, and the editability protection lock. Phase 0 is a stub; the
// orchestration lands across Phases 2-6.
type Service struct {
	store  *Store
	logger *zap.Logger
}

func NewService(store *Store, logger *zap.Logger) *Service {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Service{store: store, logger: logger}
}
