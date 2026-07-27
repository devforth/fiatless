package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNoWork        = errors.New("no XRPL withdrawal is ready")
	ErrNotAdmitted   = errors.New("XRPL withdrawal is not admitted for signing")
	ErrInvalidStore  = errors.New("invalid XRPL outbound store")
	ErrSigningFailed = errors.New("XRPL signing failed")
	ErrStateConflict = errors.New("XRPL outbound state changed underneath the worker")
)

const (
	serializer       = "xrpl-binary-v1"
	signerKeyVersion = "local-signer-v1"
	// maxLedgerWindow mirrors migration 44's CHECK. It is stated here too so a
	// misconfiguration fails in Go with a readable message rather than as a
	// constraint violation from three layers down.
	maxLedgerWindow = 256
	// xrpDecimals: 1 XRP is 1_000_000 drops.
	xrpDecimals = 6
)

// Signer owns the account key. Keeping it an interface is what stops the SDK's
// wallet type and the key itself reaching the durable layer.
type Signer interface {
	// Address is the classic r-address this lane sends from. It must match the
	// network's activated chain_signer_bindings row.
	Address() string
	// Sign returns the signed blob and the transaction hash, in that order.
	// rippled's hash is uppercase bare hex; normalising it is the caller's job.
	Sign(payment map[string]any) (blob string, hash string, err error)
}

type Store struct{ db *gorm.DB }

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, ErrInvalidStore
	}
	return &Store{db: db}, nil
}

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

// Execution is the admitted withdrawal a signing acts on.
type Execution struct {
	Lease Lease
	// AmountDrops is what must reach the destination.
	AmountDrops        int64
	Amount             string
	NativeChainAssetID uuid.UUID
	NativeDecimals     int
	DestinationAddress string
	DestinationTag     *uint32
	SourceAddress      string
}

// PreparedTransaction is the durable evidence one signing produced.
type PreparedTransaction struct {
	WithdrawalID              uuid.UUID
	WithdrawalFencingToken    int64
	SignedTransactionIntentID uuid.UUID
	BroadcastAttemptID        uuid.UUID
	BroadcastAttemptToken     uuid.UUID
	PrincipalReservationID    uuid.UUID
	FeeReservationID          uuid.UUID
	TxHash                    string
	AccountSequence           uint32
	LastLedgerSequence        uint32
	FeeDrops                  int64
	blob                      string
}

// SignedBlob is the exact hex to submit. A retry must send these bytes unchanged.
func (p PreparedTransaction) SignedBlob() string { return p.blob }

// SigningRequest carries the network-derived values a signing needs.
type SigningRequest struct {
	// Account is read in one call so the sequence and the ledger cannot describe
	// different moments.
	Account AccountState
	// LedgerWindow is how many ledgers the transaction stays includable for.
	// Shorter proves a non-send sooner; longer tolerates more delay. Bounded
	// because an unbounded window makes the proof unreachable in practice.
	LedgerWindow uint32
	// FeeDrops is what the transaction offers to burn.
	FeeDrops   int64
	ProviderID string
}

// Claim takes the next ready XRPL withdrawal under a fenced lease.
func (s *Store) Claim(
	ctx context.Context, owner string, networkIDs []uuid.UUID, leaseDuration time.Duration,
) (*Execution, error) {
	if s == nil || s.db == nil || ctx == nil || owner == "" ||
		len(networkIDs) == 0 || leaseDuration <= 0 {
		return nil, ErrInvalidStore
	}
	var execution *Execution
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var claimed struct {
			WithdrawalID uuid.UUID `gorm:"column:id"`
			ProjectID    uuid.UUID `gorm:"column:project_id"`
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
			Fence        int64     `gorm:"column:lease_fencing_token"`
			Attempts     int64     `gorm:"column:attempt_count"`
			ExpiresAt    time.Time `gorm:"column:lease_expires_at"`
		}
		result := tx.Raw(`
			UPDATE withdrawals AS target
			   SET status = 'signing',
			       next_attempt_at = NULL,
			       lease_owner = ?,
			       lease_acquired_at = clock_timestamp(),
			       lease_expires_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
			       lease_fencing_token = target.lease_fencing_token + 1,
			       attempt_count = target.attempt_count + 1,
			       last_attempt_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE target.id = (
			       SELECT candidate.id
			         FROM withdrawals AS candidate
			         JOIN chain_runtime_identities AS runtime
			           ON runtime.blockchain_id = candidate.blockchain_id
			          AND runtime.namespace = 'xrpl'
			          AND runtime.activated_at <= clock_timestamp()
			        WHERE candidate.blockchain_id IN ?
			          AND candidate.status = 'queued'
			          AND (candidate.next_attempt_at IS NULL OR
			               candidate.next_attempt_at <= clock_timestamp())
			          AND candidate.attempt_count < candidate.max_attempts
			        ORDER BY candidate.created_at, candidate.id
			        FOR UPDATE SKIP LOCKED
			        LIMIT 1
			 )
			RETURNING target.id, target.project_id, target.blockchain_id,
			          target.chain_asset_id, target.lease_fencing_token,
			          target.attempt_count, target.lease_expires_at
		`, owner, leaseDuration.Microseconds(), networkIDs).Scan(&claimed)
		if result.Error != nil {
			return fmt.Errorf("claim XRPL withdrawal: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrNoWork
		}
		lease := Lease{
			WithdrawalID: claimed.WithdrawalID, ProjectID: claimed.ProjectID,
			BlockchainID: claimed.BlockchainID, ChainAssetID: claimed.ChainAssetID,
			Owner: owner, FencingToken: claimed.Fence,
			AttemptCount: claimed.Attempts, ExpiresAt: claimed.ExpiresAt.UTC(),
		}
		loaded, err := loadExecution(tx, lease)
		if err != nil {
			return err
		}
		execution = &loaded
		return nil
	})
	if err != nil {
		return nil, err
	}
	return execution, nil
}

// loadExecution re-reads the claimed withdrawal under its lease.
//
// XRPL admits only the native standard here. IOUs are not decoded by the
// canonical runtime, so an IOU withdrawal could be signed and sent and then never
// settled — nothing would observe it arriving. Refusing is the honest outcome
// until the decoder and the allowlist grow IOU support together.
func loadExecution(tx *gorm.DB, lease Lease) (Execution, error) {
	var row struct {
		AmountAtomic       string    `gorm:"column:amount_atomic"`
		Amount             string    `gorm:"column:amount"`
		NativeAssetID      uuid.UUID `gorm:"column:native_asset_id"`
		NativeDecimals     int       `gorm:"column:native_decimals"`
		DestinationAddress string    `gorm:"column:destination_address"`
		DestinationTag     *int64    `gorm:"column:destination_tag"`
		SourceAddress      string    `gorm:"column:source_address"`
	}
	result := tx.Raw(`
		SELECT (withdrawal.amount * power(10::numeric, asset.decimals))::numeric(78,0)::text
		           AS amount_atomic,
		       withdrawal.amount::text AS amount,
		       native_asset.id AS native_asset_id,
		       native_asset.decimals AS native_decimals,
		       withdrawal.destination_address,
		       withdrawal.destination_tag,
		       signer.main_address AS source_address
		  FROM withdrawals AS withdrawal
		  JOIN blockchains AS blockchain ON blockchain.id = withdrawal.blockchain_id
		  JOIN chains AS chain ON chain.id = blockchain.chain_id AND chain.is_active
		  JOIN chain_assets AS asset
		    ON asset.id = withdrawal.chain_asset_id
		   AND asset.blockchain_id = withdrawal.blockchain_id
		   AND asset.standard = 'native'
		   AND asset.amount_model = 'atomic_integer'
		   AND asset.decimals IS NOT NULL
		  JOIN chain_asset_states AS asset_state
		    ON asset_state.chain_asset_id = asset.id
		   AND asset_state.state = 'active'
		   AND asset_state.withdraw_enabled
		   AND asset_state.allowlist_revision = withdrawal.allowlist_revision
		  JOIN chain_assets AS native_asset
		    ON native_asset.blockchain_id = withdrawal.blockchain_id
		   AND native_asset.coin_id = chain.native_coin_id
		   AND native_asset.standard = 'native'
		   AND native_asset.decimals IS NOT NULL
		  JOIN chain_signer_bindings AS signer
		    ON signer.blockchain_id = withdrawal.blockchain_id
		   AND signer.activated_at <= clock_timestamp()
		 WHERE withdrawal.id = ?
		   AND withdrawal.project_id = ?
		   AND withdrawal.blockchain_id = ?
		   AND withdrawal.status = 'signing'
		   AND withdrawal.lease_owner = ?
		   AND withdrawal.lease_fencing_token = ?
		 FOR SHARE OF withdrawal, asset, asset_state, native_asset, signer
	`, lease.WithdrawalID, lease.ProjectID, lease.BlockchainID,
		lease.Owner, lease.FencingToken).Scan(&row)
	if result.Error != nil {
		return Execution{}, fmt.Errorf("load XRPL withdrawal execution: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return Execution{}, ErrNotAdmitted
	}
	drops, err := dropsFromAtomic(row.AmountAtomic)
	if err != nil {
		return Execution{}, err
	}
	execution := Execution{
		Lease: lease, AmountDrops: drops, Amount: row.Amount,
		NativeChainAssetID: row.NativeAssetID, NativeDecimals: row.NativeDecimals,
		DestinationAddress: row.DestinationAddress, SourceAddress: row.SourceAddress,
	}
	if row.DestinationTag != nil {
		// A destination tag routes funds inside a hosted wallet. Sending without
		// one to an exchange that requires it loses the payment, so an
		// out-of-range value is refused rather than truncated.
		if *row.DestinationTag < 0 || *row.DestinationTag > 4294967295 {
			return Execution{}, fmt.Errorf(
				"XRPL destination tag %d is out of range", *row.DestinationTag)
		}
		tag := uint32(*row.DestinationTag)
		execution.DestinationTag = &tag
	}
	return execution, nil
}

// dropsFromAtomic refuses anything that does not fit rather than truncating: a
// truncated amount is a payment for the wrong sum that looks like a valid one.
func dropsFromAtomic(atomic string) (int64, error) {
	value, ok := new(big.Int).SetString(atomic, 10)
	if !ok {
		return 0, fmt.Errorf("invalid durable XRPL atomic amount %q", atomic)
	}
	if !value.IsInt64() || value.Sign() <= 0 {
		return 0, fmt.Errorf("XRPL withdrawal amount %s is not a usable drop count", atomic)
	}
	return value.Int64(), nil
}

func databaseTime(tx *gorm.DB) (time.Time, error) {
	var now time.Time
	if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		return time.Time{}, fmt.Errorf("read database time: %w", err)
	}
	return now.UTC(), nil
}
