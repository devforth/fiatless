package bitcoinoutbound

import (
	"context"
	"fmt"
	"time"

	"fiatless/internal/bitcoinutxo"
	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNoWork        = outbound.ErrNoWork
	ErrNotAdmitted   = outbound.ErrNotAdmitted
	ErrInvalidStore  = outbound.ErrInvalidStore
	ErrSigningFailed = outbound.ErrSigningFailed
)

type SigningPlan struct {
	Coins           []bitcoinutxo.Candidate
	RecipientScript []byte
	RecipientSat    int64
	ChangeScript    []byte
	ChangeSat       int64
}

type SignedTransaction struct {
	// Exact bytes; a rebroadcast resends them unchanged.
	Wire   []byte
	TxID   string
	SHA256 [32]byte
	VSize  int
	// Measured on the built transaction, not taken from the plan.
	InputSat int64
	FeeSat   int64
}

type Store struct {
	db           *gorm.DB
	reservations *bitcoinutxo.Store
	lane         *outbound.Store
}

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, ErrInvalidStore
	}
	reservations, err := bitcoinutxo.NewStore(db)
	if err != nil {
		return nil, err
	}
	lane, err := outbound.NewStore(db, outbound.Lane{
		Name: "Bitcoin", Namespace: "bip122", Protocol: "bitcoin", Serializer: "bitcoin-raw-v1",
	})
	if err != nil {
		return nil, err
	}
	return &Store{db: db, reservations: reservations, lane: lane}, nil
}

type Lease = outbound.Lease

type Execution struct {
	Lease              Lease
	AmountSat          int64
	Amount             string
	NativeChainAssetID uuid.UUID
	NativeDecimals     int
	DestinationAddress string
	SourceAddress      string
}

type PreparedTransaction struct {
	outbound.Prepared
	CoinReservationID uuid.UUID
	TxID              string
	FeeSat            int64
}

func (p PreparedTransaction) SignedTransactionBytes() []byte { return p.Wire() }

type SigningRequest struct {
	FeeRateSatPerVByte int64
	// The UTXO hold, not an expiry: nothing expires on Bitcoin.
	CoinLeaseDuration time.Duration
	ProviderID        string
	// The node's check of the signed bytes, which spend coins, before anything is held or recorded; nil skips it
	// (direct callers only).
	DryRun func(ctx context.Context, wire []byte, coins []uuid.UUID) error
}

// An open operator case owns the withdrawal.
const parkedCandidateFilter = `
			          AND NOT EXISTS (
			              SELECT 1 FROM outbound_reconciliation_cases AS parked
			               WHERE parked.withdrawal_id = candidate.id
			                 AND parked.status NOT IN ('resolved', 'cancelled')
			          )`

// Ungated: the worker claims through claimFundable.
func (s *Store) Claim(
	ctx context.Context,
	owner string,
	networkIDs []uuid.UUID,
	leaseDuration time.Duration,
) (*Execution, error) {
	return s.claim(ctx, owner, networkIDs, leaseDuration, parkedCandidateFilter)
}

func (s *Store) claim(
	ctx context.Context,
	owner string,
	networkIDs []uuid.UUID,
	leaseDuration time.Duration,
	candidateFilter string,
) (*Execution, error) {
	if s == nil || s.lane == nil || ctx == nil {
		return nil, ErrInvalidStore
	}
	// Committed on its own: inside the claim it rolled back with a claim that found nothing, so a stranded last attempt
	// stayed signing for good.
	if err := requeueStrandedSigning(s.db.WithContext(ctx), networkIDs); err != nil {
		return nil, err
	}
	var execution Execution
	if _, err := s.lane.Claim(ctx, owner, networkIDs, leaseDuration, outbound.ClaimOptions{
		CandidateFilter: candidateFilter,
	}, func(tx *gorm.DB, lease Lease) error {
		loaded, err := loadExecution(tx, lease)
		if err != nil {
			return err
		}
		execution = loaded
		return nil
	}); err != nil {
		return nil, err
	}
	return &execution, nil
}

// Only once no send is open: a `started` attempt's bytes may be out until CloseStrandedSends closes it.
// Needed because protect_withdrawal_lease_fence refuses a `signing` row to a second owner.
func requeueStrandedSigning(tx *gorm.DB, networkIDs []uuid.UUID) error {
	result := tx.Exec(`
		WITH picked AS (
		    SELECT candidate.id,
		           -- A re-send closed unanswered is refunded, as Broadcast refunds one the node did not answer.
		           EXISTS (
		               SELECT 1 FROM outbound_broadcast_attempts AS sent
		                WHERE sent.withdrawal_id = candidate.id
		                  AND sent.withdrawal_fencing_token = candidate.lease_fencing_token
		                  AND sent.safe_error_code = ?)
		           AND NOT EXISTS (
		               SELECT 1 FROM signed_transaction_intents AS intent
		                WHERE intent.withdrawal_id = candidate.id
		                  AND intent.withdrawal_fencing_token = candidate.lease_fencing_token) AS unanswered
		      FROM withdrawals AS candidate
		      JOIN chain_runtime_identities AS runtime
		        ON runtime.blockchain_id = candidate.blockchain_id
		       AND runtime.namespace = 'bip122'
		       AND runtime.activated_at <= clock_timestamp()
		     WHERE candidate.blockchain_id IN ?
		       AND candidate.status = 'signing'
		       AND candidate.lease_expires_at <= clock_timestamp()
		       AND NOT EXISTS (
		           SELECT 1
		             FROM outbound_broadcast_attempts AS attempt
		            WHERE attempt.withdrawal_id = candidate.id
		              AND attempt.blockchain_id = candidate.blockchain_id
		              AND attempt.status = 'started'
		       )
		     ORDER BY candidate.lease_expires_at, candidate.id
		     LIMIT 1
		       FOR UPDATE OF candidate SKIP LOCKED
		)
		UPDATE withdrawals AS stranded
		   SET status = 'queued',
		       next_attempt_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       attempt_count = stranded.attempt_count - CASE WHEN picked.unanswered THEN 1 ELSE 0 END,
		       last_error = CASE WHEN picked.unanswered THEN ? ELSE 'signing_lease_expired' END,
		       last_error_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		  FROM picked
		 WHERE stranded.id = picked.id
	`, codeSendOutcomeUnknown, networkIDs, codeSendOutcomeUnknown)
	if result.Error != nil {
		return fmt.Errorf("requeue a stranded Bitcoin signing: %w", result.Error)
	}
	return nil
}

func loadExecution(tx *gorm.DB, lease Lease) (Execution, error) {
	var row struct {
		AmountAtomic       string    `gorm:"column:amount_atomic"`
		Amount             string    `gorm:"column:amount"`
		NativeAssetID      uuid.UUID `gorm:"column:native_asset_id"`
		NativeDecimals     int       `gorm:"column:native_decimals"`
		DestinationAddress string    `gorm:"column:destination_address"`
		SourceAddress      string    `gorm:"column:source_address"`
	}
	result := tx.Raw(`
		SELECT (withdrawal.amount * power(10::numeric, asset.decimals))::numeric(78,0)::text
		           AS amount_atomic,
		       withdrawal.amount::text AS amount,
		       native_asset.id AS native_asset_id,
		       native_asset.decimals AS native_decimals,
		       withdrawal.destination_address,
		       signer.main_address AS source_address`+
		outbound.ExecutionSource(`
		   AND asset.standard = 'native'
		   AND asset.amount_model = 'atomic_integer'
		   AND asset.decimals IS NOT NULL`),
		outbound.ExecutionArgs(lease)...).Scan(&row)
	if result.Error != nil {
		return Execution{}, fmt.Errorf("load Bitcoin withdrawal execution: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return Execution{}, ErrNotAdmitted
	}
	amountSat, err := satoshisFromAtomic(row.AmountAtomic)
	if err != nil {
		return Execution{}, err
	}
	return Execution{
		Lease: lease, AmountSat: amountSat, Amount: row.Amount,
		NativeChainAssetID: row.NativeAssetID, NativeDecimals: row.NativeDecimals,
		DestinationAddress: row.DestinationAddress, SourceAddress: row.SourceAddress,
	}, nil
}
