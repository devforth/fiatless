package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"time"

	"fiatless/internal/bitcoinutxo"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNoWork        = errors.New("no Bitcoin withdrawal is ready")
	ErrNotAdmitted   = errors.New("Bitcoin withdrawal is not admitted for signing")
	ErrInvalidStore  = errors.New("invalid Bitcoin outbound store")
	ErrSigningFailed = errors.New("Bitcoin signing failed")
)

// serializer names the exact byte encoding of a signed intent. It is recorded so
// a rebroadcast can prove it is sending the same bytes a signer produced.
const serializer = "bitcoin-raw-v1"

const signerKeyVersion = "local-signer-v1"

// SigningPlan is everything the signer needs, and nothing it does not. It carries
// no database handle and no lease: signing is a pure function of coins, scripts
// and amounts.
type SigningPlan struct {
	Coins           []bitcoinutxo.Candidate
	RecipientScript []byte
	RecipientSat    int64
	ChangeScript    []byte
	// ChangeSat is zero when the leftover was below the dust limit and went to
	// the miner instead. That is an ordinary outcome, not exact change.
	ChangeSat int64
}

// SignedTransaction is what a signer returns.
type SignedTransaction struct {
	// Wire is the exact serialized transaction to broadcast. A rebroadcast must
	// send these bytes unchanged: re-signing produces a different transaction,
	// and on Bitcoin both would remain valid until one of them confirms.
	Wire []byte
	// TxID is 0x-prefixed and lowercase, like every hash in this deployment.
	TxID string
	// SHA256 is the digest of Wire, recorded so tampering between signing and
	// broadcast is detectable.
	SHA256 [32]byte
	// VSize is the transaction's virtual size, which with the fee is what proves
	// the send clears the relay floor.
	VSize int
	// InputSat and FeeSat are what the signer computed from the transaction it
	// actually built — NOT what it was asked for. They exist to be compared
	// against the reservation's own figures, which were derived independently by
	// the selector. On a UTXO chain the fee is the difference between inputs and
	// outputs, so two routes to it that disagree mean money leaves unaccounted.
	InputSat int64
	FeeSat   int64
}

// Signer owns the keys and the network parameters. Keeping it an interface is
// what stops btcd types and private keys reaching the durable layer at all.
type Signer interface {
	// TreasuryAddress is the address withdrawals spend from and change returns
	// to. It must match the network's activated chain_signer_bindings row.
	TreasuryAddress() string
	// ScriptFor derives an address's locking script, refusing an address for
	// another network.
	ScriptFor(address string) ([]byte, error)
	// SignReserved signs a transaction spending EXACTLY the coins it is given.
	SignReserved(plan SigningPlan) (SignedTransaction, error)
}

type Store struct {
	db           *gorm.DB
	reservations *bitcoinutxo.Store
}

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, ErrInvalidStore
	}
	reservations, err := bitcoinutxo.NewStore(db)
	if err != nil {
		return nil, err
	}
	return &Store{db: db, reservations: reservations}, nil
}

// Lease is one claimed withdrawal under a fenced lease.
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
	// AmountSat is the principal in satoshis: what must REACH the recipient.
	AmountSat int64
	Amount    string
	// NativeChainAssetID equals ChainAssetID on Bitcoin — there are no tokens,
	// so principal and fee are the same asset. It is kept separate anyway so the
	// accounting reads the same as every other chain's.
	NativeChainAssetID uuid.UUID
	NativeDecimals     int
	DestinationAddress string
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
	CoinReservationID         uuid.UUID
	TxID                      string
	FeeSat                    int64
	signedBytes               []byte
}

// SignedTransactionBytes returns the exact bytes to broadcast.
func (p PreparedTransaction) SignedTransactionBytes() []byte {
	return append([]byte(nil), p.signedBytes...)
}

// SigningRequest carries the caller-chosen, network-derived values a signing
// needs.
type SigningRequest struct {
	// FeeRateSatPerVByte comes from the node's own estimate, bounded by policy.
	FeeRateSatPerVByte int64
	// CoinLeaseDuration is how long the UTXO hold survives without progress. It
	// is NOT an expiry for the signed transaction — nothing expires on Bitcoin.
	CoinLeaseDuration time.Duration
	ProviderID        string
}

// Claim takes the next ready Bitcoin withdrawal under a fenced lease.
//
// It only admits withdrawals whose network runs the canonical Bitcoin runtime,
// so a withdrawal cannot be signed on a network the ledger is not scanning —
// which would spend coins nothing is watching for settlement.
func (s *Store) Claim(
	ctx context.Context,
	owner string,
	networkIDs []uuid.UUID,
	leaseDuration time.Duration,
) (*Execution, error) {
	if s == nil || s.db == nil || ctx == nil || owner == "" ||
		len(networkIDs) == 0 || leaseDuration <= 0 {
		return nil, ErrInvalidStore
	}
	leaseMicros := leaseDuration.Microseconds()

	var execution *Execution
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := requeueStrandedSigning(tx, networkIDs); err != nil {
			return err
		}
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
			       -- next_attempt_at belongs to the queued state only; the
			       -- table's own CHECK requires it cleared on the way out.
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
			          AND runtime.namespace = 'bip122'
			          AND runtime.activated_at <= clock_timestamp()
			        WHERE candidate.blockchain_id IN ?
			          AND candidate.status = 'queued'
			          AND (candidate.next_attempt_at IS NULL OR
			               candidate.next_attempt_at <= clock_timestamp())
			          AND candidate.attempt_count < candidate.max_attempts
			          -- A fenced withdrawal is one automation has already been told
			          -- it cannot finish. Claiming it again burns an attempt and a
			          -- signing lease every cycle to reach the same refusal, and
			          -- would keep doing it after a human had taken the case over.
			          AND NOT EXISTS (
			              SELECT 1 FROM outbound_reconciliation_cases AS parked
			               WHERE parked.withdrawal_id = candidate.id
			                 AND parked.status NOT IN ('resolved', 'cancelled')
			          )
			        ORDER BY candidate.created_at, candidate.id
			        FOR UPDATE SKIP LOCKED
			        LIMIT 1
			 )
			RETURNING target.id, target.project_id, target.blockchain_id,
			          target.chain_asset_id, target.lease_fencing_token,
			          target.attempt_count, target.lease_expires_at
		`, owner, leaseMicros, networkIDs).Scan(&claimed)
		if result.Error != nil {
			return fmt.Errorf("claim Bitcoin withdrawal: %w", result.Error)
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

// requeueStrandedSigning returns one withdrawal to the queue: a signing whose
// lease lapsed before it ever signed anything, so the claim below can see it.
//
// # The state this recovers
//
// Claim moves a withdrawal to `signing` in its own transaction, and the worker
// then reads a fee rate and signs. A process that dies in between — or one whose
// release itself fails — leaves the row in `signing` under a lease nobody holds,
// and nothing would ever pick it up again: the claim matches `queued` only, and
// migration 8 refuses to hand a `signing` row to a second owner. So the recovery
// is to finish the requeue the dead worker never reached, not to steal its
// lease.
//
// # Why the started-attempt exclusion is the whole safety argument
//
// A withdrawal that got as far as an intent has a `started` broadcast attempt,
// written in the same transaction, and its bytes may be on the network. That one
// is NOT requeued here: a fresh signing generation would have to produce new
// bytes, because migration 12 binds an attempt to its intent's fencing token and
// a re-claim increments it. RecoverStrandedSend finishes those instead, by
// re-sending the exact bytes that were signed. Here there is no intent at all,
// so there is nothing on the network to conflict with and no coins are held.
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

// loadExecution re-reads the claimed withdrawal under its lease and proves the
// asset is still admitted for withdrawal at the revision the withdrawal names.
//
// Bitcoin admits only the native standard: there is no token on this chain, so a
// withdrawal of anything else is a provisioning error and signing it would move a
// quantity of something that does not exist here.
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
		       signer.main_address AS source_address
		  FROM withdrawals AS withdrawal
		  JOIN blockchains AS blockchain ON blockchain.id = withdrawal.blockchain_id
		  JOIN chains AS chain
		    ON chain.id = blockchain.chain_id AND chain.is_active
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
