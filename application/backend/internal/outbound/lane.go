// Package outbound is the one withdrawal lane core: the claim, the ledger
// holds and signed evidence, the broadcast record, hash-keyed settlement and
// the recovery endings shared by every chain that signs one transaction per
// withdrawal. What differs by chain (the sidecar intent table and its guard,
// signing, classifying a node's answer, the proof a signed transaction cannot
// land, XRPL's sequence, Bitcoin's coins) comes in through callbacks.
package outbound

import (
	"context"
	"errors"
	"fmt"
	"time"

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
	// ErrClaimSigned is ReleaseUnsignedClaim's refusal: this claim's signing
	// committed, so the chain's proof of absence owns the row.
	ErrClaimSigned = errors.New("the claim's signing committed; recovery owns the withdrawal")
)

// SendOutcome is what a broadcast attempt established. Ambiguous is not a
// failure: the outcome is unknown until chain-specific evidence resolves it.
type SendOutcome string

const (
	SendAccepted  SendOutcome = "accepted"
	SendRejected  SendOutcome = "rejected"
	SendAmbiguous SendOutcome = "ambiguous"
)

// Lease is one worker's exclusive, fenced claim on a withdrawal.
type Lease struct {
	WithdrawalID uuid.UUID
	ProjectID    uuid.UUID
	BlockchainID uuid.UUID
	ChainAssetID uuid.UUID
	Owner        string
	FencingToken int64
	AttemptCount int64
	ExpiresAt    time.Time
}

// Lane names one chain in the shared statements.
type Lane struct {
	// Name is the word error messages use ("Solana").
	Name string
	// Namespace is the chain_runtime_identities namespace the claim admits, so
	// a withdrawal cannot be signed on a network the ledger is not scanning.
	Namespace string
	// Protocol is signed_transaction_intents.protocol.
	Protocol string
	// Serializer names the byte encoding of a signed intent.
	Serializer string
}

// Store owns the shared durable transitions of one chain's withdrawal lane.
type Store struct {
	db   *gorm.DB
	lane Lane
}

func NewStore(db *gorm.DB, lane Lane) (*Store, error) {
	if db == nil || lane.Name == "" || lane.Namespace == "" ||
		lane.Protocol == "" || lane.Serializer == "" {
		return nil, ErrInvalidStore
	}
	return &Store{db: db, lane: lane}, nil
}

// DatabaseTime is the one clock a decision compared to clock_timestamp() may
// be stamped with.
func DatabaseTime(tx *gorm.DB) (time.Time, error) {
	var now time.Time
	if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		return time.Time{}, fmt.Errorf("read database time: %w", err)
	}
	return now.UTC(), nil
}

func (s *Store) transaction(ctx context.Context, body func(tx *gorm.DB) error) error {
	return s.db.WithContext(ctx).Transaction(body)
}
