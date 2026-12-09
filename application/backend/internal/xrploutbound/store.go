package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNoWork        = outbound.ErrNoWork
	ErrNotAdmitted   = outbound.ErrNotAdmitted
	ErrInvalidStore  = outbound.ErrInvalidStore
	ErrSigningFailed = outbound.ErrSigningFailed
	ErrStateConflict = outbound.ErrStateConflict
)

const (
	// The longest window a payment is signed for, in ledgers.
	maxLedgerWindow = 256
	xrpDecimals     = 6
)

type Signer interface {
	// Must match the network's activated chain_signer_bindings row.
	Address() string
	// The hash is rippled's uppercase hex; the caller normalises it.
	Sign(payment map[string]any) (blob string, hash string, err error)
}

type Store struct {
	db   *gorm.DB
	lane *outbound.Store
	// The sweep instance's view: it claims, names and recovers sweeps alone, the treasury's every other kind.
	sweeps bool
}

// The kinds this store's instance claims, names and recovers, of alias withdrawal.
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
		Name: "XRPL", Namespace: "xrpl", Protocol: "xrpl",
	})
	if err != nil {
		return nil, err
	}
	return &Store{db: db, lane: lane}, nil
}

type Lease = outbound.Lease

type Execution struct {
	Lease    Lease
	Standard models.AssetStandard
	// AmountDrops is native only; an issued currency has no drops.
	AmountDrops int64
	// Exact display-unit decimal, as text so nothing rounds it.
	Amount string
	// A pair: either alone names no asset. Empty for native.
	IssuedCurrency     string
	IssuedIssuer       string
	NativeChainAssetID uuid.UUID
	NativeDecimals     int
	DestinationAddress string
	DestinationTag     *uint32
	SourceAddress      string
	Kind               models.WithdrawalKind
	// A sweep's: the deposit wallet it leaves, the path that wallet's key was derived at, and its fee ceiling in drops.
	SourceWalletID *uuid.UUID
	DerivationPath string
	MaxFeeDrops    int64
}

func (e Execution) IsIssued() bool {
	return e.Standard == models.AssetStandardXRPLIssued
}

func (e Execution) IsSweep() bool {
	return e.Kind == models.WithdrawalKindSweep
}

type PreparedTransaction struct {
	outbound.Prepared
	AccountSequence    uint32
	LastLedgerSequence uint32
	FeeDrops           int64
	blob               string
}

// SignedBlob is the exact hex to submit. A retry must send these bytes unchanged.
func (p PreparedTransaction) SignedBlob() string { return p.blob }

type SigningRequest struct {
	Account      AccountState
	LedgerWindow uint32
	FeeDrops     int64
	ProviderID   string
}

// An open operator case owns the payout: nothing claims it, waits on it or reads the node for it.
func unparked(withdrawal string) string {
	return `
			          AND NOT EXISTS (
			              SELECT 1 FROM outbound_reconciliation_cases AS parked
			               WHERE parked.withdrawal_id = ` + withdrawal + `.id
			                 AND parked.status NOT IN ('resolved', 'cancelled'))`
}

func (s *Store) Claim(
	ctx context.Context, owner string, networkIDs []uuid.UUID, leaseDuration time.Duration,
) (*Execution, error) {
	return s.claim(ctx, owner, networkIDs, leaseDuration, unparked("candidate"))
}

func (s *Store) claim(
	ctx context.Context, owner string, networkIDs []uuid.UUID, leaseDuration time.Duration,
	candidateFilter string,
) (*Execution, error) {
	if s == nil || s.lane == nil {
		return nil, ErrInvalidStore
	}
	var execution Execution
	// A sweep the core cannot admit ends at once (outbound.SweepNotAdmittedCode); one it cannot read spends attempts.
	if _, err := s.lane.Claim(ctx, owner, networkIDs, leaseDuration,
		outbound.ClaimOptions{CandidateFilter: candidateFilter, Sweeps: s.sweeps, ParkUnloadable: s.sweeps},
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
		AmountAtomic       *string    `gorm:"column:amount_atomic"`
		Amount             string     `gorm:"column:amount"`
		Standard           string     `gorm:"column:asset_standard"`
		IssuedCurrency     *string    `gorm:"column:issued_currency"`
		IssuedIssuer       *string    `gorm:"column:issued_issuer"`
		NativeAssetID      uuid.UUID  `gorm:"column:native_asset_id"`
		NativeDecimals     int        `gorm:"column:native_decimals"`
		DestinationAddress string     `gorm:"column:destination_address"`
		DestinationTag     *int64     `gorm:"column:destination_tag"`
		SourceAddress      string     `gorm:"column:source_address"`
		Treasury           string     `gorm:"column:treasury"`
		Kind               string     `gorm:"column:kind"`
		SourceWalletID     *uuid.UUID `gorm:"column:source_wallet_id"`
		DerivationPath     *string    `gorm:"column:derivation_path"`
		MaxFeeAtomic       *string    `gorm:"column:max_fee_atomic"`
	}
	result := tx.Raw(`
		SELECT CASE WHEN asset.standard = 'native'
		            THEN (withdrawal.amount * power(10::numeric, asset.decimals))::numeric(78,0)::text
		       END AS amount_atomic,
		       withdrawal.amount::text AS amount,
		       asset.standard AS asset_standard,
		       asset.identity ->> 'currency' AS issued_currency,
		       asset.identity ->> 'issuer' AS issued_issuer,
		       native_asset.id AS native_asset_id,
		       native_asset.decimals AS native_decimals,
		       withdrawal.destination_address,
		       withdrawal.destination_tag,
		       -- A sweep leaves its deposit address; every other kind the treasury.
		       COALESCE(withdrawal.source_address, signer.main_address) AS source_address,
		       signer.main_address AS treasury, withdrawal.kind, withdrawal.source_wallet_id,
		       withdrawal.max_fee_atomic::text AS max_fee_atomic,
		       (SELECT key.derivation_path
		          FROM deposit_wallets AS deposit JOIN wallets AS key ON key.id = deposit.wallet_id
		         WHERE deposit.id = withdrawal.source_wallet_id AND deposit.blockchain_id = withdrawal.blockchain_id
		           AND deposit.status = 'active' AND deposit.address = withdrawal.source_address) AS derivation_path`+
		// Each standard must carry its own amount model: drops are atomic, an issued amount has no scale.
		outbound.ExecutionSource(`
		   AND (
		         (asset.standard = 'native'
		          AND asset.amount_model = 'atomic_integer'
		          AND asset.decimals IS NOT NULL)
		      OR (asset.standard = 'xrpl_issued'
		          AND asset.amount_model = 'xrpl_decimal'
		          AND asset.decimals IS NULL
		          AND asset.identity ->> 'currency' IS NOT NULL
		          AND asset.identity ->> 'issuer' IS NOT NULL)
		       )`),
		outbound.ExecutionArgs(lease)...).Scan(&row)
	if result.Error != nil {
		return Execution{}, fmt.Errorf("load XRPL withdrawal execution: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return Execution{}, ErrNotAdmitted
	}
	execution := Execution{
		Lease: lease, Standard: models.AssetStandard(row.Standard), Amount: row.Amount,
		NativeChainAssetID: row.NativeAssetID, NativeDecimals: row.NativeDecimals,
		DestinationAddress: row.DestinationAddress, SourceAddress: row.SourceAddress,
		Kind: models.WithdrawalKind(row.Kind), SourceWalletID: row.SourceWalletID,
	}
	if execution.IsSweep() {
		// XRP alone (deposit wallets hold no trust lines), from an active deposit wallet to the bound treasury.
		if row.MaxFeeAtomic == nil || row.DerivationPath == nil || row.SourceWalletID == nil ||
			execution.Standard != models.AssetStandardNative || row.DestinationAddress != row.Treasury {
			return Execution{}, ErrNotAdmitted
		}
		maxFee, err := strconv.ParseInt(*row.MaxFeeAtomic, 10, 64)
		if err != nil || maxFee <= 0 {
			return Execution{}, ErrNotAdmitted
		}
		execution.DerivationPath, execution.MaxFeeDrops = *row.DerivationPath, maxFee
	}
	switch execution.Standard {
	case models.AssetStandardNative:
		if row.AmountAtomic == nil {
			return Execution{}, errors.New("native XRPL withdrawal produced no drops amount")
		}
		drops, err := dropsFromAtomic(*row.AmountAtomic)
		if err != nil {
			return Execution{}, err
		}
		execution.AmountDrops = drops
	case models.AssetStandardXRPLIssued:
		if row.IssuedCurrency == nil || row.IssuedIssuer == nil {
			return Execution{}, errors.New("XRPL issued asset carries no (currency, issuer) identity")
		}
		execution.IssuedCurrency, execution.IssuedIssuer = *row.IssuedCurrency, *row.IssuedIssuer
	default:
		// Unreachable while the join admits exactly two standards.
		return Execution{}, fmt.Errorf(
			"%w: XRPL withdrawals do not support asset standard %q",
			ErrNotAdmitted, row.Standard)
	}
	if row.DestinationTag != nil {
		// Refused, not truncated: a tag routes funds inside a hosted wallet.
		if *row.DestinationTag < 0 || *row.DestinationTag > 4294967295 {
			return Execution{}, fmt.Errorf(
				"XRPL destination tag %d is out of range", *row.DestinationTag)
		}
		tag := uint32(*row.DestinationTag)
		execution.DestinationTag = &tag
	}
	return execution, nil
}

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
