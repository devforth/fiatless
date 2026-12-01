package tronoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/outbound"
	"fiatless/internal/sqlfrag"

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
	// The sweep instance's view: it claims and recovers sweeps alone, the treasury's every other kind.
	sweeps bool
}

// The kinds this store's instance claims and recovers, of alias withdrawal.
func (s *Store) ownKinds(withdrawal string) string {
	if s.sweeps {
		return ` AND ` + withdrawal + `.kind = 'sweep'`
	}
	return ` AND ` + withdrawal + `.kind <> 'sweep'`
}

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, ErrInvalidStore
	}
	lane, err := outbound.NewStore(db, outbound.Lane{
		Name: "Tron", Namespace: "tron", Protocol: "tron",
	})
	if err != nil {
		return nil, err
	}
	return &Store{db: db, lane: lane}, nil
}

type Lease = outbound.Lease

type Execution struct {
	Lease              Lease
	Kind               models.WithdrawalKind
	AmountAtomic       string
	Amount             string
	AssetStandard      string
	AssetDecimals      int
	ContractAddress    *string
	NativeChainAssetID uuid.UUID
	NativeDecimals     uint32
	DestinationAddress string
	SourceAddress      string
	// A sweep's: its deposit wallet, its fee cap in sun, and whether it waited on a gas top-up.
	SourceWalletID *uuid.UUID
	MaxFeeSun      *big.Int
	AfterTopUp     bool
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
	// A sweep's: today's bandwidth price, burned beside the fee limit inside its row's cap.
	BandwidthPerByte int64
	ProviderID       string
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
	// The payouts' fee-limit hold is the treasury's: a sweep prices its own fee at its claim.
	options.Sweeps = s.sweeps
	if !s.sweeps {
		options.CandidateFilter = notHeldOverTheFeeLimit("candidate") + options.CandidateFilter
	}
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
		AmountAtomic       string     `gorm:"column:amount_atomic"`
		Amount             string     `gorm:"column:amount"`
		AssetStandard      string     `gorm:"column:asset_standard"`
		AssetDecimals      int        `gorm:"column:asset_decimals"`
		ContractAddress    *string    `gorm:"column:contract_address"`
		NativeAssetID      uuid.UUID  `gorm:"column:native_asset_id"`
		NativeDecimals     int        `gorm:"column:native_decimals"`
		DestinationAddress string     `gorm:"column:destination_address"`
		SourceAddress      string     `gorm:"column:source_address"`
		Treasury           string     `gorm:"column:treasury"`
		Kind               string     `gorm:"column:kind"`
		SourceWalletID     *uuid.UUID `gorm:"column:source_wallet_id"`
		MaxFeeAtomic       *string    `gorm:"column:max_fee_atomic"`
		AfterTopUp         bool       `gorm:"column:after_top_up"`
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
		       -- A sweep leaves its deposit address; every other kind the treasury.
		       COALESCE(withdrawal.source_address, signer.main_address) AS source_address,
		       signer.main_address AS treasury,
		       withdrawal.kind, withdrawal.source_wallet_id,
		       withdrawal.max_fee_atomic::text AS max_fee_atomic,
		       withdrawal.after_withdrawal_id IS NOT NULL AS after_top_up`+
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
	execution := Execution{
		Lease: lease, Kind: models.WithdrawalKind(row.Kind), AmountAtomic: row.AmountAtomic, Amount: row.Amount,
		AssetStandard: row.AssetStandard, AssetDecimals: row.AssetDecimals,
		ContractAddress: row.ContractAddress, NativeChainAssetID: row.NativeAssetID,
		NativeDecimals:     uint32(row.NativeDecimals),
		DestinationAddress: row.DestinationAddress, SourceAddress: row.SourceAddress,
		SourceWalletID: row.SourceWalletID, AfterTopUp: row.AfterTopUp,
	}
	if execution.Kind != models.WithdrawalKindSweep {
		return execution, nil
	}
	// A sweep pays the bound treasury alone, under its own cap.
	maxFee, ok := new(big.Int), row.MaxFeeAtomic != nil
	if ok {
		_, ok = maxFee.SetString(*row.MaxFeeAtomic, 10)
	}
	if !ok || maxFee.Sign() <= 0 || !maxFee.IsInt64() || row.SourceWalletID == nil ||
		row.DestinationAddress != row.Treasury {
		return Execution{}, ErrNotAdmitted
	}
	execution.MaxFeeSun = maxFee
	return execution, nil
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
				Principal: principalHold, Fee: feeHold, KeyReference: outbound.KeyReference(signer, lease.BlockchainID),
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
			signed_transaction_intent_id, withdrawal_id, blockchain_id, expiration, contract_address
		) VALUES (?, ?, ?, ?, ?)
	`, prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.BlockchainID, parameters.Expiration, parameters.ContractAddress)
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
	holds := ` FROM outbound_fee_limit_holds AS held WHERE ` + sqlfrag.FeeLimitHoldActive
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
