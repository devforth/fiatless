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
}

const fencedCandidateFilter = `
			          AND NOT EXISTS (
			              SELECT 1 FROM outbound_reconciliation_cases AS parked
			               WHERE parked.withdrawal_id = candidate.id
			                 AND parked.status NOT IN ('resolved', 'cancelled')
			          )
			          -- DO NOT SPEND AN ATTEMPT ON A PRECONDITION: the Bitcoin
			          -- half of the rule internal/outbound/claim.go states for
			          -- scanner lag. A treasury whose coins are momentarily all
			          -- reserved is WAITING, not failing -- a burst of payouts
			          -- takes them, and the change from the first is unspendable
			          -- until its transaction confirms. The claim increments
			          -- attempt_count before the selector is ever asked, so ten
			          -- turns of that ordinary window retire the payout as
			          -- failed/attempts_exhausted with the treasury solvent.
			          -- Observed on signet 2026-09-16: three payouts issued
			          -- together, two settled, the third burned all ten attempts
			          -- and died with 1,375,375 sat sitting available.
			          --
			          -- Refunding the attempt instead is not available here and
			          -- that is deliberate: protect_withdrawal_... admits a
			          -- change to attempt_count ONLY on a fenced signing claim,
			          -- where the reconciliation-case trigger beside it also
			          -- admits an exact no-send deferral. So withdrawals get the
			          -- gate and cases get the refund, by design.
			          --
			          -- A GATE, NOT THE FENCE. It mirrors lockAvailableCoins on
			          -- which coins exist -- at the custody main address, the
			          -- creating transaction not reverted -- and compares their
			          -- total against the amount ALONE. Selection still owns
			          -- fees, dust and change, so a claim that fails on those is
			          -- a genuine fault and still costs an attempt, exactly as
			          -- the scanner-lag gate leaves its trigger authoritative.
			          --
			          -- Only 'available' is counted, and a coin reserved for THIS
			          -- withdrawal deliberately is not. It cannot matter: the
			          -- reservation and the intent are written in one transaction
			          -- inside lane.Prepare, so a withdrawal holding coins always
			          -- has an intent, and the clause above has already let it
			          -- through. An earlier draft counted them anyway; the whole
			          -- suite stayed green with that clause deleted, which is what
			          -- redundant is. Re-signing over the same outpoints is
			          -- ActiveForWithdrawalTx's job, not this gate's.
			          --
			          -- 100000000 is not configuration: amount_sat is satoshi by
			          -- name and Bitcoin's eight decimals are fixed by the
			          -- protocol, which is why the decoder hardcodes them too.
			          AND (
			              -- Only a withdrawal that has never signed anything is
			              -- WAITING for coins. Once an intent exists its bytes may
			              -- be on the network and recovery owns the row: adoption
			              -- finishes it, or attempts run out and
			              -- ParkUnresolvableSigning opens an operator case, which
			              -- is what those attempts are FOR. Gating it would fence
			              -- a stranded payment away from the very path that
			              -- resolves it. The same line ParkUnresolvableSigning
			              -- draws: "One that never reached an intent has no bytes
			              -- on any network and no coins held, and is an ordinary
			              -- retry rather than an incident."
			              EXISTS (
			                  SELECT 1 FROM bitcoin_transaction_intents AS signed
			                   WHERE signed.withdrawal_id = candidate.id
			                     AND signed.blockchain_id = candidate.blockchain_id
			              )
			              OR EXISTS (
			                  SELECT 1
			                    FROM bitcoin_utxos AS coin
			                    JOIN chain_transactions AS creator
			                      ON creator.id = coin.chain_transaction_id
			                     AND creator.blockchain_id = coin.blockchain_id
			                     AND creator.state <> 'reverted'
			                    JOIN chain_signer_bindings AS custody
			                      ON custody.blockchain_id = coin.blockchain_id
			                     AND custody.main_address = coin.address
			                   WHERE coin.blockchain_id = candidate.blockchain_id
			                     AND coin.status = 'available'
			                  HAVING sum(coin.amount_sat) >= candidate.amount * 100000000
			              )
			          )`

func (s *Store) Claim(
	ctx context.Context,
	owner string,
	networkIDs []uuid.UUID,
	leaseDuration time.Duration,
) (*Execution, error) {
	if s == nil || s.lane == nil {
		return nil, ErrInvalidStore
	}
	var execution Execution
	if _, err := s.lane.Claim(ctx, owner, networkIDs, leaseDuration, outbound.ClaimOptions{
		Before: func(tx *gorm.DB) error {
			return requeueStrandedSigning(tx, networkIDs)
		},
		CandidateFilter: fencedCandidateFilter,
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

// Only for signings that signed nothing: a `started` attempt's bytes may be out (RecoverStrandedSend).
// Needed because protect_withdrawal_lease_fence refuses a `signing` row to a second owner.
func requeueStrandedSigning(tx *gorm.DB, networkIDs []uuid.UUID) error {
	result := tx.Exec(`
		UPDATE withdrawals AS stranded
		   SET status = 'queued',
		       next_attempt_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_error = 'signing_lease_expired', last_error_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE stranded.id = (
		       SELECT candidate.id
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
		        FOR UPDATE SKIP LOCKED
		        LIMIT 1
		 )
	`, networkIDs)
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
