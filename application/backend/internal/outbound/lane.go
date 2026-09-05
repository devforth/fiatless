// Package outbound is the one withdrawal lane core.
//
// The claim, the ledger holds and the signed evidence a signing records, the
// broadcast record, the hash-keyed settlement and the recovery endings are the
// same statements on every chain that signs one transaction per withdrawal;
// they lived as four copies that had already drifted from each other. What
// differs by right — the sidecar intent table and its guard, signing, the
// classification of a node's answer, the proof that a signed transaction can
// no longer land, XRPL's sequence allocation, Bitcoin's coin reservation —
// stays in the chain packages, which hand it in through the callbacks here.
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
	// committed, so a transaction may be includable and the chain's own proof
	// of absence — not a release — owns the row from here.
	ErrClaimSigned = errors.New("the claim's signing committed; recovery owns the withdrawal")
)

// SendOutcome is what a broadcast attempt established. Ambiguous is not a
// failure: the outcome is unknown, and which chain-specific evidence makes it
// knowable is the lane's business.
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
	// Serializer names the exact byte encoding of a signed intent, recorded so
	// a rebroadcast can prove it sends the bytes a signer produced.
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
