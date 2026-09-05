package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/outbound"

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

// Store is the XRPL withdrawal lane: the shared claim, holds, evidence,
// broadcast record and settlement live in the lane core; what is XRPL's by
// right — the account sequence allocation, the issued-currency refusals, the
// xrpl_transaction_intents sidecar and its single-send guard, and the ledger
// window proof — lives here.
type Store struct {
	db   *gorm.DB
	lane *outbound.Store
}

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, ErrInvalidStore
	}
	lane, err := outbound.NewStore(db, outbound.Lane{
		Name: "XRPL", Namespace: "xrpl", Protocol: "xrpl", Serializer: "xrpl-binary-v1",
	})
	if err != nil {
		return nil, err
	}
	return &Store{db: db, lane: lane}, nil
}

type Lease = outbound.Lease

// Execution is the admitted withdrawal a signing acts on.
type Execution struct {
	Lease Lease
	// Standard is 'native' or 'xrpl_issued', and it decides the SHAPE of the
	// Payment's Amount field rather than merely which asset moved: XRP is a
	// drops string, an issued currency is a {currency, issuer, value} object.
	Standard models.AssetStandard
	// AmountDrops is what must reach the destination. Native only — an issued
	// currency has no drops and no fixed scale, and a zero here is meaningless
	// rather than free.
	AmountDrops int64
	// Amount is the exact decimal the withdrawal is for, in display units. It is
	// the ONLY amount an issued payment has, and it is carried as text end to
	// end so nothing rounds it.
	Amount string
	// IssuedCurrency and IssuedIssuer are the asset's identity, read from the
	// immutable chain_assets row. Empty for native. They travel as a pair
	// everywhere because either alone names no asset.
	IssuedCurrency     string
	IssuedIssuer       string
	NativeChainAssetID uuid.UUID
	NativeDecimals     int
	DestinationAddress string
	DestinationTag     *uint32
	SourceAddress      string
}

// IsIssued reports whether this execution pays an issued currency.
func (e Execution) IsIssued() bool {
	return e.Standard == models.AssetStandardXRPLIssued
}

// PreparedTransaction is the durable evidence one signing produced.
type PreparedTransaction struct {
	outbound.Prepared
	AccountSequence    uint32
	LastLedgerSequence uint32
	FeeDrops           int64
	blob               string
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

// loadExecution re-reads the claimed withdrawal under its lease.
//
// Two standards are admitted, and the join pairs each one with the amount model
// it must carry. That pairing is the point: an issued currency stored as
// atomic_integer would be scaled by a fixed number of decimals it does not have,
// silently truncating the amount; a native asset stored as xrpl_decimal would
// have no decimals to convert drops with. Either mismatch is a wrong payment
// that looks like a valid one, so neither is claimable at all.
func loadExecution(tx *gorm.DB, lease Lease) (Execution, error) {
	var row struct {
		AmountAtomic       *string   `gorm:"column:amount_atomic"`
		Amount             string    `gorm:"column:amount"`
		Standard           string    `gorm:"column:asset_standard"`
		IssuedCurrency     *string   `gorm:"column:issued_currency"`
		IssuedIssuer       *string   `gorm:"column:issued_issuer"`
		NativeAssetID      uuid.UUID `gorm:"column:native_asset_id"`
		NativeDecimals     int       `gorm:"column:native_decimals"`
		DestinationAddress string    `gorm:"column:destination_address"`
		DestinationTag     *int64    `gorm:"column:destination_tag"`
		SourceAddress      string    `gorm:"column:source_address"`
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
		       signer.main_address AS source_address
		  FROM withdrawals AS withdrawal
		  JOIN blockchains AS blockchain ON blockchain.id = withdrawal.blockchain_id
		  JOIN chains AS chain ON chain.id = blockchain.chain_id AND chain.is_active
		  JOIN chain_assets AS asset
		    ON asset.id = withdrawal.chain_asset_id
		   AND asset.blockchain_id = withdrawal.blockchain_id
		   AND (
		         (asset.standard = 'native'
		          AND asset.amount_model = 'atomic_integer'
		          AND asset.decimals IS NOT NULL)
		      OR (asset.standard = 'xrpl_issued'
		          AND asset.amount_model = 'xrpl_decimal'
		          AND asset.decimals IS NULL
		          AND asset.identity ->> 'currency' IS NOT NULL
		          AND asset.identity ->> 'issuer' IS NOT NULL)
		       )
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
	execution := Execution{
		Lease: lease, Standard: models.AssetStandard(row.Standard), Amount: row.Amount,
		NativeChainAssetID: row.NativeAssetID, NativeDecimals: row.NativeDecimals,
		DestinationAddress: row.DestinationAddress, SourceAddress: row.SourceAddress,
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
		// Both, never one. A currency without its issuer names no asset, and
		// signing a Payment with a half-identity would either be malformed or,
		// worse, resolve to some other issuer's paper.
		execution.IssuedCurrency, execution.IssuedIssuer = *row.IssuedCurrency, *row.IssuedIssuer
	default:
		// The join above admits exactly two standards, so this is unreachable
		// unless it changes. Refusing beats signing for a standard whose Amount
		// shape this lane has never decided on.
		return Execution{}, fmt.Errorf(
			"%w: XRPL withdrawals do not support asset standard %q",
			ErrNotAdmitted, row.Standard)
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
