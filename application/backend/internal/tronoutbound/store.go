package tronoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNoWork        = outbound.ErrNoWork
	ErrLeaseLost     = errors.New("Tron withdrawal lease was lost")
	ErrNotAdmitted   = outbound.ErrNotAdmitted
	ErrSigningFailed = outbound.ErrSigningFailed
	ErrStillLive     = errors.New("Tron transaction can still be included")
	ErrNothingLanded = errors.New("no signed Tron transaction has been observed on chain")
	ErrInvalidStore  = outbound.ErrInvalidStore
	ErrStateConflict = outbound.ErrStateConflict
)

type Store struct {
	db   *gorm.DB
	lane *outbound.Store
}

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, ErrInvalidStore
	}
	lane, err := outbound.NewStore(db, outbound.Lane{
		Name: "Tron", Namespace: "tron", Protocol: "tron", Serializer: "tron-protobuf-v1",
	})
	if err != nil {
		return nil, err
	}
	return &Store{db: db, lane: lane}, nil
}

type Lease = outbound.Lease

type Execution struct {
	Lease              Lease
	AmountAtomic       string
	Amount             string
	AssetStandard      string
	AssetDecimals      int
	ContractAddress    *string
	NativeChainAssetID uuid.UUID
	NativeDecimals     uint32
	DestinationAddress string
	SourceAddress      string
}

type PreparedTransaction struct {
	outbound.Prepared
	Expiration time.Time
}

// The exact bytes to broadcast; a rebroadcast must send them unchanged.
func (p PreparedTransaction) SignedTransactionBytes() []byte { return p.Wire() }

type ReferenceBlock struct {
	Number int64
	ID     []byte
}

type SigningRequest struct {
	Reference       ReferenceBlock
	ExpirationAfter time.Duration
	MaximumFeeSun   *big.Int
	// FeeLimitSun caps energy on a contract call; ignored for a native transfer.
	FeeLimitSun int64
	ProviderID  string
	// The worker's pre-claim read; nil skips the treasury fence (direct callers only).
	Treasury *TreasuryReading
}

func (s *Store) Claim(
	ctx context.Context,
	owner string,
	networkIDs []uuid.UUID,
	leaseDuration time.Duration,
) (*Execution, error) {
	return s.claim(ctx, owner, networkIDs, leaseDuration, outbound.ClaimOptions{})
}

func (s *Store) claim(
	ctx context.Context,
	owner string,
	networkIDs []uuid.UUID,
	leaseDuration time.Duration,
	options outbound.ClaimOptions,
) (*Execution, error) {
	if s == nil || s.lane == nil {
		return nil, ErrInvalidStore
	}
	options.CandidateFilter = notHeldOverTheFeeLimit("candidate") + options.CandidateFilter
	var execution Execution
	if _, err := s.lane.Claim(ctx, owner, networkIDs, leaseDuration, options,
		func(tx *gorm.DB, lease Lease) error {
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

func loadExecution(tx *gorm.DB, lease Lease) (Execution, error) {
	var row struct {
		AmountAtomic       string    `gorm:"column:amount_atomic"`
		Amount             string    `gorm:"column:amount"`
		AssetStandard      string    `gorm:"column:asset_standard"`
		AssetDecimals      int       `gorm:"column:asset_decimals"`
		ContractAddress    *string   `gorm:"column:contract_address"`
		NativeAssetID      uuid.UUID `gorm:"column:native_asset_id"`
		NativeDecimals     int       `gorm:"column:native_decimals"`
		DestinationAddress string    `gorm:"column:destination_address"`
		SourceAddress      string    `gorm:"column:source_address"`
	}
	result := tx.Raw(`
		SELECT (withdrawal.amount * power(10::numeric, asset.decimals))::numeric(78,0)::text
		           AS amount_atomic,
		       withdrawal.amount::text AS amount,
		       asset.standard AS asset_standard,
		       asset.decimals AS asset_decimals,
		       asset.identity ->> 'contract_address' AS contract_address,
		       native_asset.id AS native_asset_id,
		       native_asset.decimals AS native_decimals,
		       withdrawal.destination_address,
		       signer.main_address AS source_address`+
		outbound.ExecutionSource(`
		   AND asset.standard IN ('native', 'tron_trc20')
		   AND asset.amount_model = 'atomic_integer'
		   AND asset.decimals IS NOT NULL`),
		outbound.ExecutionArgs(lease)...).Scan(&row)
	if result.Error != nil {
		return Execution{}, fmt.Errorf("load Tron withdrawal execution: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return Execution{}, ErrNotAdmitted
	}
	if row.NativeDecimals < 0 || row.NativeDecimals > 38 || row.AssetDecimals < 0 {
		return Execution{}, ErrNotAdmitted
	}
	if row.AssetStandard == "tron_trc20" && row.ContractAddress == nil {
		return Execution{}, ErrNotAdmitted
	}
	return Execution{
		Lease: lease, AmountAtomic: row.AmountAtomic, Amount: row.Amount,
		AssetStandard: row.AssetStandard, AssetDecimals: row.AssetDecimals,
		ContractAddress: row.ContractAddress, NativeChainAssetID: row.NativeAssetID,
		NativeDecimals:     uint32(row.NativeDecimals),
		DestinationAddress: row.DestinationAddress, SourceAddress: row.SourceAddress,
	}, nil
}

// The intent insert guard refuses a signing while a previous one could still be included.
func (s *Store) PrepareSignedTransaction(
	ctx context.Context,
	lease Lease,
	signer Signer,
	request SigningRequest,
) (PreparedTransaction, error) {
	if s == nil || s.lane == nil || ctx == nil || signer == nil {
		return PreparedTransaction{}, ErrInvalidStore
	}
	if request.ExpirationAfter <= 0 || request.ExpirationAfter > maxExpirationWindow {
		return PreparedTransaction{}, fmt.Errorf(
			"%w: expiration window must be positive and at most %s",
			ErrInvalidRequest, maxExpirationWindow)
	}
	if request.MaximumFeeSun == nil || request.MaximumFeeSun.Sign() <= 0 {
		return PreparedTransaction{}, fmt.Errorf(
			"%w: a positive maximum fee is required", ErrInvalidRequest)
	}
	// The hold must cover what is signed: the fee limit and the bandwidth burned beside it.
	if new(big.Int).Add(big.NewInt(request.FeeLimitSun), big.NewInt(trc20BandwidthCeilingSun)).
		Cmp(request.MaximumFeeSun) > 0 {
		return PreparedTransaction{}, fmt.Errorf(
			"%w: the held fee does not cover the fee limit and its bandwidth", ErrInvalidRequest)
	}

	var signed SignedTransaction
	prepared, err := s.lane.Prepare(ctx, lease,
		outbound.PrepareOptions{ProviderID: request.ProviderID, LedgerFee: request.MaximumFeeSun},
		func(tx *gorm.DB, now time.Time) (outbound.Signed, error) {
			execution, err := loadExecution(tx, lease)
			if err != nil {
				return outbound.Signed{}, err
			}
			principal, err := ledger.ParseExactAmount(execution.Amount)
			if err != nil {
				return outbound.Signed{}, errors.New("invalid durable Tron withdrawal principal")
			}
			maximumFee, err := ledger.ExactAmountFromAtomic(
				request.MaximumFeeSun, execution.NativeDecimals)
			if err != nil || maximumFee.IsZero() {
				return outbound.Signed{}, errors.New("invalid durable Tron maximum fee")
			}
			accounts, err := outbound.LockAccounts(tx, lease, execution.NativeChainAssetID)
			if err != nil {
				return outbound.Signed{}, err
			}
			if request.Treasury != nil {
				if err := checkTreasury(tx, lease, *request.Treasury, request.MaximumFeeSun); err != nil {
					return outbound.Signed{}, err
				}
			}
			principalHold, feeHold, err := outbound.HoldsFor(
				accounts, lease, principal, execution.NativeChainAssetID, maximumFee)
			if err != nil {
				return outbound.Signed{}, err
			}
			amount, ok := new(big.Int).SetString(execution.AmountAtomic, 10)
			if !ok {
				return outbound.Signed{}, errors.New("invalid durable Tron atomic amount")
			}
			signingRequest := Request{
				RefBlockNumber: request.Reference.Number, RefBlockID: request.Reference.ID,
				Timestamp: now, Expiration: now.Add(request.ExpirationAfter),
				From: execution.SourceAddress, To: execution.DestinationAddress,
				AmountSun: amount,
			}
			if execution.AssetStandard == "tron_trc20" {
				signingRequest.Contract = execution.ContractAddress
				signingRequest.FeeLimitSun = request.FeeLimitSun
			}
			signed, err = BuildSignedTransaction(signer, signingRequest)
			if err != nil {
				return outbound.Signed{}, fmt.Errorf("%w: %v", ErrSigningFailed, err)
			}
			return outbound.Signed{
				Wire: signed.WireBytes(), TxHash: signed.TxHash(), Identity: signed.ProtocolIdentity(),
				Principal: principalHold, Fee: feeHold,
				Sidecar: func(tx *gorm.DB, prepared outbound.Prepared) error {
					return insertTronIntent(tx, prepared, execution, signed)
				},
			}, nil
		})
	if err != nil {
		return PreparedTransaction{}, err
	}
	return PreparedTransaction{Prepared: prepared, Expiration: signed.Parameters().Expiration}, nil
}

func insertTronIntent(
	tx *gorm.DB,
	prepared outbound.Prepared,
	execution Execution,
	signed SignedTransaction,
) error {
	parameters := signed.Parameters()
	result := tx.Exec(`
		INSERT INTO tron_transaction_intents (
			signed_transaction_intent_id, withdrawal_id, blockchain_id,
			ref_block_number, ref_block_bytes, ref_block_hash,
			transaction_timestamp, expiration, fee_limit_sun,
			source_address, destination_address, contract_address, amount_sun
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?::numeric)
	`, prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.BlockchainID,
		parameters.RefBlockNumber, parameters.RefBlockBytes, parameters.RefBlockHash,
		parameters.TransactionTimestamp, parameters.Expiration, parameters.FeeLimitSun,
		parameters.SourceAddress, parameters.DestinationAddress,
		parameters.ContractAddress, parameters.AmountSun)
	if result.Error != nil {
		return fmt.Errorf("persist Tron transaction intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist Tron transaction intent: no row inserted")
	}
	return nil
}

// Far past one retry: the claimed payout alone asks the price at each retry, and its check writes the hold again.
const feeLimitHold = 10 * time.Minute

// A token held over its fee limit leaves its payouts unclaimed, but for the one whose check held it; a hold whose
// payout left the queue (failed or reaped) holds nothing, so the next payout asks the price.
func notHeldOverTheFeeLimit(payout string) string {
	// A subquery, never a join: each hold reads its payout by key whatever the statistics say.
	holds := ` FROM outbound_fee_limit_holds AS held
		 WHERE held.held_until > clock_timestamp()
		   AND (SELECT holder.status FROM withdrawals AS holder WHERE holder.id = held.withdrawal_id) IN
		       ('queued', 'signing')`
	return `
		AND (` + payout + `.chain_asset_id <> ALL (ARRAY(SELECT held.chain_asset_id` + holds + `))
		     OR ` + payout + `.id = ANY (ARRAY(SELECT held.withdrawal_id` + holds + `)))`
}

// One row for the token, written at each fee check: its payouts wait unclaimed and unwritten, so none spends an attempt.
func (s *Store) holdBackOverTheFeeLimit(ctx context.Context, lease Lease) error {
	if err := s.db.WithContext(ctx).Exec(`
		INSERT INTO outbound_fee_limit_holds (blockchain_id, chain_asset_id, withdrawal_id, held_until, updated_at)
		VALUES (?, ?, ?, clock_timestamp() + make_interval(secs => ? / 1000000.0), clock_timestamp())
		ON CONFLICT (blockchain_id, chain_asset_id) DO UPDATE
		   SET withdrawal_id = EXCLUDED.withdrawal_id, held_until = EXCLUDED.held_until,
		       updated_at = EXCLUDED.updated_at
	`, lease.BlockchainID, lease.ChainAssetID, lease.WithdrawalID, feeLimitHold.Microseconds()).Error; err != nil {
		return fmt.Errorf("hold back the Tron token's payouts over the fee limit: %w", err)
	}
	return nil
}

// A payout of the token fits again: the hold ends and its payouts are claimed again.
func (s *Store) endFeeLimitHold(ctx context.Context, lease Lease) error {
	if err := s.db.WithContext(ctx).Exec(`
		DELETE FROM outbound_fee_limit_holds WHERE blockchain_id = ? AND chain_asset_id = ?`,
		lease.BlockchainID, lease.ChainAssetID).Error; err != nil {
		return fmt.Errorf("end the Tron token's hold over the fee limit: %w", err)
	}
	return nil
}

func (s *Store) FailUnsignedClaim(ctx context.Context, lease Lease, code, message string) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	err := s.lane.FailUnsignedClaim(ctx, lease, code, message)
	if errors.Is(err, outbound.ErrClaimSigned) {
		return ErrStillLive
	}
	return err
}

// Refuses once this claim has an intent: that case belongs to the expiry proof.
func (s *Store) ReleaseClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string,
) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	err := s.lane.ReleaseUnsignedClaim(ctx, lease, retryDelay, code)
	if errors.Is(err, outbound.ErrClaimSigned) {
		return ErrStillLive
	}
	return err
}
