package evmsweep

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

var (
	ErrNoPlanningSession     = errors.New("no eligible EVM sweep planning session")
	ErrLeaseLost             = errors.New("EVM sweep planning lease lost")
	ErrPolicyDrift           = errors.New("EVM sweep planning policy drift")
	ErrPolicyUnavailable     = errors.New("EVM sweep deployment policy unavailable on this replica")
	ErrCheckpointUnavailable = errors.New(
		"EVM sweep canonical checkpoint is temporarily unavailable",
	)
	ErrSessionConflict = errors.New("EVM sweep session request conflicts with existing work")
	ErrCustodyIdentity = errors.New("EVM sweep wallet custody identity is inconsistent")
)

// QueueSessionRequest contains only caller-owned command identity. Mutable
// chain policy, the allowlist revision, treasury, and cutoff are resolved and
// pinned by PostgreSQL inside Store.QueueSession.
type QueueSessionRequest struct {
	ProjectID    uuid.UUID
	BlockchainID uuid.UUID
	ChainAssetID uuid.UUID
	RequestToken uuid.UUID
	CreatedBy    string
}

// PlanningLease is the database-fenced ownership token for one planning pass.
type PlanningLease struct {
	SessionID         uuid.UUID
	ProjectID         uuid.UUID
	BlockchainID      uuid.UUID
	ChainAssetID      uuid.UUID
	AllowlistRevision int64
	Owner             string
	FencingToken      int64
	AttemptCount      int
	MaxAttempts       int
	AcquiredAt        time.Time
	ExpiresAt         time.Time
	PlanningCutoffAt  time.Time
	Cursor            *uuid.UUID
}

// PlanningPage describes one atomically persisted wallet page.
type PlanningPage struct {
	Scanned   int
	Enrolled  int
	Skipped   int
	Cursor    *uuid.UUID
	Completed bool
}
