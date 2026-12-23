// Package outbound is the withdrawal lane core shared by chains that sign one transaction per withdrawal.
package outbound

import (
	"context"
	"errors"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/dbclock"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNoWork          = errors.New("no withdrawal is ready")
	ErrNotAdmitted     = errors.New("withdrawal is not admitted for signing")
	ErrInvalidStore    = errors.New("invalid outbound store")
	ErrSigningFailed   = errors.New("signing failed")
	ErrStateConflict   = errors.New("outbound state changed underneath the worker")
	ErrNothingToSettle = errors.New("no withdrawal is ready to settle")
	ErrClaimSigned     = errors.New("the claim's signing committed; recovery owns the withdrawal")
)

// Ambiguous is not a failure: the tx may still land until chain evidence resolves it.
type SendOutcome string

const (
	SendAccepted  SendOutcome = "accepted"
	SendRejected  SendOutcome = "rejected"
	SendAmbiguous SendOutcome = "ambiguous"
)

type Lease struct {
	WithdrawalID uuid.UUID
	BlockchainID uuid.UUID
	ChainAssetID uuid.UUID
	Owner        string
	FencingToken int64
	AttemptCount int64
	ExpiresAt    time.Time
}

type Lane struct {
	Name string
	// Namespace confines claims to networks the ledger is scanning.
	Namespace string
	Protocol  string
	// Its treasury signs gas top-ups, each only to an address its deposit key derives.
	GasTopUps bool
}

type Store struct {
	db   *gorm.DB
	lane Lane
}

func NewStore(db *gorm.DB, lane Lane) (*Store, error) {
	if db == nil || lane.Name == "" || lane.Namespace == "" || lane.Protocol == "" {
		return nil, ErrInvalidStore
	}
	return &Store{db: db, lane: lane}, nil
}

// Stamp any time a CHECK compares to clock_timestamp() with this, never the app clock.
func DatabaseTime(tx *gorm.DB) (time.Time, error) { return dbclock.Wall(tx) }

func (s *Store) transaction(ctx context.Context, body func(tx *gorm.DB) error) error {
	return s.db.WithContext(ctx).Transaction(body)
}
