package tronoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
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

// Store is the Tron withdrawal lane: the shared claim, holds, evidence,
// broadcast record and settlement live in the lane core; what is Tron's by
// right — the reference block and expiration a signing commits to, the
// tron_transaction_intents sidecar and its single-send guard, and the expiry
// proof — lives here.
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

// Lease is one worker's exclusive, fenced claim on a withdrawal.
type Lease = outbound.Lease

// Execution is everything the signing step needs, read under the lease.
type Execution struct {
	Lease Lease
	// AmountAtomic is the withdrawal's principal in the asset's smallest unit.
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

// PreparedTransaction is the durable evidence one signing produced.
type PreparedTransaction struct {
	outbound.Prepared
	Expiration time.Time
}

// SignedTransactionBytes returns the exact bytes to broadcast. A rebroadcast
// must send these unchanged: re-signing would produce a different transaction
// that could be included alongside this one.
func (p PreparedTransaction) SignedTransactionBytes() []byte { return p.Wire() }

// ReferenceBlock is the node-observed block a signing commits to.
type ReferenceBlock struct {
	Number int64
	ID     []byte
}

// SigningRequest carries the caller-chosen, network-derived values a signing
// needs. The expiration window is bounded here rather than by the caller so no
// deployment can sign a transaction that stays spendable indefinitely.
type SigningRequest struct {
	Reference       ReferenceBlock
	ExpirationAfter time.Duration
	// MaximumFeeSun is the ceiling held against the project's native balance.
	MaximumFeeSun *big.Int
	// FeeLimitSun caps energy on a contract call; ignored for a native transfer.
	FeeLimitSun int64
	ProviderID  string
}

// Claim takes the next ready Tron withdrawal under a fenced lease. It only
// admits withdrawals whose network runs the canonical Tron runtime, so a
// withdrawal cannot be signed on a network the ledger is not scanning.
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
	if _, err := s.lane.Claim(ctx, owner, networkIDs, leaseDuration, outbound.ClaimOptions{},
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
		       signer.main_address AS source_address
		  FROM withdrawals AS withdrawal
		  JOIN blockchains AS blockchain ON blockchain.id = withdrawal.blockchain_id
		  JOIN chains AS chain
		    ON chain.id = blockchain.chain_id AND chain.is_active
		  JOIN chain_assets AS asset
		    ON asset.id = withdrawal.chain_asset_id
		   AND asset.blockchain_id = withdrawal.blockchain_id
		   AND asset.standard IN ('native', 'tron_trc20')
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

// PrepareSignedTransaction reserves both holds, signs exactly one transaction,
// and records it with a started broadcast attempt — all in one transaction.
// Migration 32's guard refuses the intent while a previous one for the same
// withdrawal could still be included, which is what makes a double send
// impossible on a chain with no nonce.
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

	var signed SignedTransaction
	prepared, err := s.lane.Prepare(ctx, lease, outbound.PrepareOptions{ProviderID: request.ProviderID},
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
			signed_transaction_intent_id, withdrawal_id, project_id, blockchain_id,
			ref_block_number, ref_block_bytes, ref_block_hash,
			transaction_timestamp, expiration, fee_limit_sun,
			source_address, destination_address, contract_address, amount_sun
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?::numeric)
	`, prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.ProjectID, execution.Lease.BlockchainID,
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

// ReleaseClaim returns a claimed withdrawal to the queue after a cycle that
// produced no signed transaction, recording why in a safe code. It refuses
// while THIS claim has an intent: that case belongs to the recovery loop's
// expiry proof, which owns releasing the holds.
func (s *Store) ReleaseClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string,
) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	if strings.TrimSpace(code) == "" {
		return fmt.Errorf("%w: a safe error code is required", ErrInvalidStore)
	}
	err := s.lane.ReleaseUnsignedClaim(ctx, lease, retryDelay, code)
	if errors.Is(err, outbound.ErrClaimSigned) {
		return ErrStillLive
	}
	return err
}
