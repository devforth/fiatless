package solanaoutbound

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"time"

	chainsolana "fiatless/internal/chainsync/solana"
	"fiatless/internal/ledger"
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
	// Not a fault: the blockhash has not aged out, so nothing can be concluded yet.
	ErrStillLive = errors.New("Solana transaction can still be included")
)

const (
	// A blockhash is valid for 150 blocks; mirrors ck_solana_transaction_intents_window.
	maxBlockhashWindow = 150
	lamportDecimals    = 9
)

type TransferPlan struct {
	From string
	To   string
	// Atomic unit: lamports when Mint is empty, else the mint's unit at Decimals.
	Amount    uint64
	Blockhash string

	// Empty means native SOL; the fields below are the SPL case.
	Mint                     string
	Decimals                 uint8
	SourceTokenAccount       string
	DestinationTokenAccount  string
	CreateDestinationAccount bool
}

type Signer interface {
	// Must equal the network's activated chain_signer_bindings row exactly.
	Address() string
	// Returns the base64 transaction and its base58 signature.
	Sign(plan TransferPlan) (encoded string, signature string, err error)
}

type Store struct {
	db   *gorm.DB
	lane *outbound.Store
}

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, ErrInvalidStore
	}
	lane, err := outbound.NewStore(db, outbound.Lane{
		Name: "Solana", Namespace: "solana", Protocol: "solana", Serializer: "solana-binary-v1",
	})
	if err != nil {
		return nil, err
	}
	return &Store{db: db, lane: lane}, nil
}

type Lease = outbound.Lease

type Execution struct {
	Lease         Lease
	AmountAtomic  uint64
	Amount        string
	AssetDecimals int
	// Mint is empty for a native withdrawal; it alone makes this an SPL execution.
	Mint               string
	NativeChainAssetID uuid.UUID
	NativeDecimals     int
	DestinationAddress string
	SourceAddress      string
}

type PreparedTransaction struct {
	outbound.Prepared
	// RentReservationID is nil unless this transaction funds a destination token account.
	RentReservationID    *uuid.UUID
	Blockhash            string
	LastValidBlockHeight uint64
	FeeLamports          int64
	RentLamports         int64
	encoded              string
}

// EncodedTransaction is the exact base64 to submit; a retry must send it unchanged.
func (p PreparedTransaction) EncodedTransaction() string { return p.encoded }

type SigningRequest struct {
	Window                         BlockhashWindow
	FeeLamports                    int64
	ProviderID                     string
	DestinationAccountRentLamports int64
	// Also where the rent is zero: an address an outsider funded to the minimum still has to be opened.
	CreateDestinationAccount bool
	// The worker's pre-claim read; nil skips the rent-exempt fence (direct callers only).
	Treasury *TreasuryBalance
}

// An unloadable claim is parked, not rolled back, or a poison row is reclaimed every cycle.
func (s *Store) Claim(
	ctx context.Context, owner string, networkIDs []uuid.UUID, leaseDuration time.Duration,
) (*Execution, error) {
	return s.claim(ctx, owner, networkIDs, leaseDuration, outbound.ClaimOptions{ParkUnloadable: true})
}

func (s *Store) claim(
	ctx context.Context, owner string, networkIDs []uuid.UUID, leaseDuration time.Duration,
	options outbound.ClaimOptions,
) (*Execution, error) {
	if s == nil || s.lane == nil {
		return nil, ErrInvalidStore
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

// Scaled by the asset's own decimals: scaling a token by SOL's 9 would overpay.
func loadExecution(tx *gorm.DB, lease Lease) (Execution, error) {
	var row struct {
		AmountAtomic       string    `gorm:"column:amount_atomic"`
		Amount             string    `gorm:"column:amount"`
		AssetDecimals      int       `gorm:"column:asset_decimals"`
		Mint               *string   `gorm:"column:mint"`
		NativeAssetID      uuid.UUID `gorm:"column:native_asset_id"`
		NativeDecimals     int       `gorm:"column:native_decimals"`
		DestinationAddress string    `gorm:"column:destination_address"`
		SourceAddress      string    `gorm:"column:source_address"`
	}
	result := tx.Raw(`
		SELECT (withdrawal.amount * power(10::numeric, asset.decimals))::numeric(78,0)::text
		           AS amount_atomic,
		       withdrawal.amount::text AS amount,
		       asset.decimals AS asset_decimals,
		       CASE WHEN asset.standard = 'solana_spl'
		            THEN asset.identity ->> 'mint' END AS mint,
		       native_asset.id AS native_asset_id,
		       native_asset.decimals AS native_decimals,
		       withdrawal.destination_address,
		       signer.main_address AS source_address`+
		outbound.ExecutionSource(`
		   AND asset.standard IN ('native', 'solana_spl')
		   AND asset.amount_model = 'atomic_integer'
		   AND asset.decimals IS NOT NULL`),
		outbound.ExecutionArgs(lease)...).Scan(&row)
	if result.Error != nil {
		return Execution{}, fmt.Errorf("load Solana withdrawal execution: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return Execution{}, ErrNotAdmitted
	}
	atomic, err := atomicAmount(row.AmountAtomic)
	if err != nil {
		return Execution{}, err
	}
	execution := Execution{
		Lease: lease, AmountAtomic: atomic, Amount: row.Amount,
		AssetDecimals:      row.AssetDecimals,
		NativeChainAssetID: row.NativeAssetID, NativeDecimals: row.NativeDecimals,
		DestinationAddress: row.DestinationAddress, SourceAddress: row.SourceAddress,
	}
	if row.Mint != nil {
		// Ingestion's own normaliser: the decoder matches a mint against this spelling.
		mint, err := chainsolana.NormalizeAddress(*row.Mint)
		if err != nil {
			return Execution{}, fmt.Errorf("%w: allowlisted mint is unusable: %v",
				ErrNotAdmitted, err)
		}
		if execution.AssetDecimals < 0 || execution.AssetDecimals > 255 {
			return Execution{}, fmt.Errorf("%w: mint %s has unusable decimals %d",
				ErrNotAdmitted, mint, execution.AssetDecimals)
		}
		execution.Mint = mint
	}
	return execution, nil
}

// Rent is held like any spend, or two withdrawals can each count the same lamports.
func (s *Store) PrepareSignedTransaction(
	ctx context.Context, lease Lease, signer Signer, request SigningRequest,
) (PreparedTransaction, error) {
	if s == nil || s.lane == nil || ctx == nil || signer == nil {
		return PreparedTransaction{}, ErrInvalidStore
	}
	if request.FeeLamports <= 0 {
		return PreparedTransaction{}, fmt.Errorf(
			"%w: a positive fee is required", ErrInvalidStore)
	}
	if request.DestinationAccountRentLamports < 0 {
		return PreparedTransaction{}, fmt.Errorf(
			"%w: rent cannot be negative", ErrInvalidStore)
	}
	window := request.Window
	if window.Blockhash == "" || window.CurrentHeight == 0 ||
		window.LastValidBlockHeight <= window.CurrentHeight {
		return PreparedTransaction{}, fmt.Errorf(
			"%w: the blockhash window is not forward-looking", ErrInvalidStore)
	}
	if window.LastValidBlockHeight-window.CurrentHeight > maxBlockhashWindow {
		return PreparedTransaction{}, fmt.Errorf(
			"%w: a blockhash is valid for at most %d blocks",
			ErrInvalidStore, maxBlockhashWindow)
	}

	var (
		encoded      string
		rentLamports int64
	)
	prepared, err := s.lane.Prepare(ctx, lease, outbound.PrepareOptions{
		// One active hold per purpose (uq_withdrawal_reservations_active): release the prior attempt's first.
		ReleasePriorHoldsReason: "resigned_after_blockhash_expiry",
		ProviderID:              request.ProviderID,
		LedgerFee:               big.NewInt(request.FeeLamports),
	}, func(tx *gorm.DB, _ time.Time) (outbound.Signed, error) {
		execution, err := loadExecution(tx, lease)
		if err != nil {
			return outbound.Signed{}, err
		}
		// Compared exactly: base58 is case significant.
		if signer.Address() != execution.SourceAddress {
			return outbound.Signed{}, fmt.Errorf("%w: signer %q is not the network's bound signer %q",
				ErrNotAdmitted, signer.Address(), execution.SourceAddress)
		}
		accounts, err := outbound.LockAccounts(tx, lease, execution.NativeChainAssetID)
		if err != nil {
			return outbound.Signed{}, err
		}
		if request.Treasury != nil {
			if err := checkTreasuryFloor(tx, lease, *request.Treasury, request.FeeLamports); err != nil {
				return outbound.Signed{}, err
			}
		}
		plan, err := transferPlan(execution, window, request)
		if err != nil {
			return outbound.Signed{}, err
		}
		var signature string
		encoded, signature, err = signer.Sign(plan)
		if err != nil {
			return outbound.Signed{}, fmt.Errorf("%w: %v", ErrSigningFailed, err)
		}
		if encoded == "" || signature == "" {
			return outbound.Signed{}, fmt.Errorf("%w: signer returned no transaction or signature", ErrSigningFailed)
		}
		// Ingestion's normaliser: Solana reports base58, the database stores 0x-hex.
		txHash, err := chainsolana.NormalizeSignature(signature)
		if err != nil {
			return outbound.Signed{}, fmt.Errorf("%w: %v", ErrSigningFailed, err)
		}
		raw, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return outbound.Signed{}, fmt.Errorf("%w: signer returned a non-base64 transaction: %v", ErrSigningFailed, err)
		}

		principal, err := ledger.ParseExactAmount(execution.Amount)
		if err != nil {
			return outbound.Signed{}, errors.New("invalid durable Solana withdrawal principal")
		}
		fee, err := ledger.ExactAmountFromAtomic(
			big.NewInt(request.FeeLamports), uint32(execution.NativeDecimals))
		if err != nil || fee.IsZero() {
			return outbound.Signed{}, errors.New("invalid durable Solana network fee")
		}
		principalHold, feeHold, err := outbound.HoldsFor(
			accounts, lease, principal, execution.NativeChainAssetID, fee)
		if err != nil {
			return outbound.Signed{}, err
		}
		signed := outbound.Signed{
			Wire: raw, TxHash: txHash,
			Identity: map[string]any{
				"kind":                    "solana_transfer",
				"recent_blockhash":        window.Blockhash,
				"last_valid_block_height": window.LastValidBlockHeight,
			},
			Principal: principalHold, Fee: feeHold,
		}
		if plan.CreateDestinationAccount && request.DestinationAccountRentLamports > 0 {
			rentLamports = request.DestinationAccountRentLamports
			rent, err := ledger.ExactAmountFromAtomic(
				big.NewInt(rentLamports), uint32(execution.NativeDecimals))
			if err != nil || rent.IsZero() {
				return outbound.Signed{}, errors.New("invalid durable Solana account rent")
			}
			signed.Extra = []outbound.Hold{{
				Purpose: "account_rent", AccountID: feeHold.AccountID,
				AssetID: execution.NativeChainAssetID, Amount: rent,
			}}
		}
		signed.Sidecar = func(tx *gorm.DB, prepared outbound.Prepared) error {
			return insertSolanaIntent(
				tx, prepared.SignedTransactionIntentID, execution, plan, window,
				request.FeeLamports, rentLamports)
		}
		return signed, nil
	})
	if err != nil {
		return PreparedTransaction{}, err
	}
	result := PreparedTransaction{
		Prepared:  prepared,
		Blockhash: window.Blockhash, LastValidBlockHeight: window.LastValidBlockHeight,
		FeeLamports: request.FeeLamports, RentLamports: rentLamports, encoded: encoded,
	}
	if len(prepared.ExtraReservationIDs) == 1 {
		rentReservationID := prepared.ExtraReservationIDs[0]
		result.RentReservationID = &rentReservationID
	}
	return result, nil
}

// Also decides a ledger fact: only a plan that creates the account takes a rent hold.
func transferPlan(
	execution Execution, window BlockhashWindow, request SigningRequest,
) (TransferPlan, error) {
	plan := TransferPlan{
		From: execution.SourceAddress, To: execution.DestinationAddress,
		Amount: execution.AmountAtomic, Blockhash: window.Blockhash,
	}
	if execution.Mint == "" {
		if request.DestinationAccountRentLamports != 0 || request.CreateDestinationAccount {
			return TransferPlan{}, fmt.Errorf(
				"%w: a native Solana transfer creates no token account", ErrInvalidStore)
		}
		return plan, nil
	}
	source, err := AssociatedTokenAccount(execution.SourceAddress, execution.Mint)
	if err != nil {
		return TransferPlan{}, fmt.Errorf("%w: %v", ErrSigningFailed, err)
	}
	destination, err := AssociatedTokenAccount(execution.DestinationAddress, execution.Mint)
	if err != nil {
		return TransferPlan{}, fmt.Errorf("%w: %v", ErrSigningFailed, err)
	}
	plan.Mint = execution.Mint
	plan.Decimals = uint8(execution.AssetDecimals)
	plan.SourceTokenAccount = source
	plan.DestinationTokenAccount = destination
	plan.CreateDestinationAccount = request.CreateDestinationAccount || request.DestinationAccountRentLamports > 0
	return plan, nil
}

func insertSolanaIntent(
	tx *gorm.DB, intentID uuid.UUID, execution Execution,
	plan TransferPlan, window BlockhashWindow, feeLamports, rentLamports int64,
) error {
	// Amounts travel as decimal text: a u64 above MaxInt64 has no Go integer parameter type.
	var (
		lamports    *string
		mint        *string
		tokenAmount *string
		source      *string
		destination *string
	)
	amount := strconv.FormatUint(execution.AmountAtomic, 10)
	if plan.Mint == "" {
		lamports = &amount
	} else {
		mint, tokenAmount = &plan.Mint, &amount
		source, destination = &plan.SourceTokenAccount, &plan.DestinationTokenAccount
	}
	result := tx.Exec(`
		INSERT INTO solana_transaction_intents (
			signed_transaction_intent_id, withdrawal_id, blockchain_id,
			recent_blockhash, last_valid_block_height, signed_at_block_height,
			source_address, destination_address, amount_lamports, fee_lamports,
			token_mint, token_amount, source_token_account,
			destination_token_account, rent_lamports
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?::bigint, ?, ?, ?::numeric, ?, ?, ?)
	`, intentID, execution.Lease.WithdrawalID,
		execution.Lease.BlockchainID,
		window.Blockhash, window.LastValidBlockHeight, window.CurrentHeight,
		execution.SourceAddress, execution.DestinationAddress,
		lamports, feeLamports,
		mint, tokenAmount, source, destination, rentLamports)
	if result.Error != nil {
		return fmt.Errorf("persist Solana transaction intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist Solana transaction intent: no row inserted")
	}
	return nil
}

func atomicAmount(atomic string) (uint64, error) {
	value, ok := new(big.Int).SetString(atomic, 10)
	if !ok {
		return 0, fmt.Errorf("invalid durable Solana atomic amount %q", atomic)
	}
	if value.Sign() <= 0 || !value.IsUint64() {
		return 0, fmt.Errorf("Solana withdrawal amount %s is not a usable atomic amount", atomic)
	}
	return value.Uint64(), nil
}
