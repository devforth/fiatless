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
	// ErrStillLive means the signed transaction's blockhash has not aged out,
	// so nothing can be concluded yet; it is not a fault.
	ErrStillLive = errors.New("Solana transaction can still be included")
)

const (
	// maxBlockhashWindow mirrors ck_solana_transaction_intents_window: a
	// blockhash is valid for 150 blocks.
	maxBlockhashWindow = 150
	lamportDecimals    = 9
)

// TransferPlan is everything the signer needs. It carries no key and no database
// handle: signing is a pure function of the transfer and its blockhash.
type TransferPlan struct {
	From string
	To   string
	// Amount is in the asset's own atomic unit: lamports when Mint is empty,
	// else the mint's unit at Decimals (2.5 USDC is 2500000). Full u64.
	Amount    uint64
	Blockhash string

	// Mint empty means native SOL. Everything below is the SPL case.
	Mint string
	// Decimals goes into the instruction so the cluster checks it against the mint.
	Decimals uint8
	// SourceTokenAccount and DestinationTokenAccount are derived from From and
	// To; the signer re-derives them rather than trusting these.
	SourceTokenAccount      string
	DestinationTokenAccount string
	// CreateDestinationAccount funds the destination's token account in the
	// same transaction; the instruction is idempotent, so a race is a no-op.
	CreateDestinationAccount bool
}

// Signer owns the account key.
type Signer interface {
	// Address is the base58 pubkey this lane sends from; it must equal the
	// network's activated chain_signer_bindings row exactly.
	Address() string
	// Sign returns the base64 transaction and its base58 signature.
	Sign(plan TransferPlan) (encoded string, signature string, err error)
}

// Store is the Solana withdrawal lane: internal/outbound holds the shared
// claim, holds, evidence, broadcast and settlement; the blockhash window, the
// rent hold, the solana_transaction_intents sidecar and the horizon proof live here.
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
	Lease Lease
	// AmountAtomic is in the withdrawal asset's own unit, u64-wide.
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

// SigningRequest carries the network-derived values a signing needs.
type SigningRequest struct {
	// Window's blockhash and expiry come from one call.
	Window BlockhashWindow
	// FeeLamports is what the transaction will pay.
	FeeLamports int64
	ProviderID  string
	// DestinationAccountRentLamports funds the destination's token account, as
	// the node reported it; zero when it exists, ignored for a native withdrawal.
	DestinationAccountRentLamports int64
}

// Claim takes the next ready Solana withdrawal under a fenced lease. An
// unloadable claim is parked, not rolled back: a rollback would undo the
// attempt count and a poison row would be reclaimed every cycle.
func (s *Store) Claim(
	ctx context.Context, owner string, networkIDs []uuid.UUID, leaseDuration time.Duration,
) (*Execution, error) {
	if s == nil || s.lane == nil {
		return nil, ErrInvalidStore
	}
	var execution Execution
	if _, err := s.lane.Claim(ctx, owner, networkIDs, leaseDuration,
		outbound.ClaimOptions{ParkUnloadable: true},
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

// loadExecution re-reads the claimed withdrawal under its lease. The amount is
// scaled by the withdrawal asset's own decimals: scaling a token by 9 would
// send hundreds of times the amount requested.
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
		       signer.main_address AS source_address
		  FROM withdrawals AS withdrawal
		  JOIN blockchains AS blockchain ON blockchain.id = withdrawal.blockchain_id
		  JOIN chains AS chain ON chain.id = blockchain.chain_id AND chain.is_active
		  JOIN chain_assets AS asset
		    ON asset.id = withdrawal.chain_asset_id
		   AND asset.blockchain_id = withdrawal.blockchain_id
		   AND asset.standard IN ('native', 'solana_spl')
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

// PrepareSignedTransaction signs one withdrawal and records the evidence. Rent
// is held like any other spend: without a hold two withdrawals opening two
// accounts can each believe the same lamports are available.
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
		// Release the previous attempt's ledger holds before taking this one's:
		// uq_withdrawal_reservations_active permits one active hold per purpose.
		ReleasePriorHoldsReason: "resigned_after_blockhash_expiry",
		ProviderID:              request.ProviderID,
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
		if plan.CreateDestinationAccount {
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

// transferPlan turns one admitted execution into the transfer to sign. The ATA
// decision lives here because it also decides a ledger fact: a plan that
// creates the account takes a rent hold, and one that does not must not.
func transferPlan(
	execution Execution, window BlockhashWindow, request SigningRequest,
) (TransferPlan, error) {
	plan := TransferPlan{
		From: execution.SourceAddress, To: execution.DestinationAddress,
		Amount: execution.AmountAtomic, Blockhash: window.Blockhash,
	}
	if execution.Mint == "" {
		if request.DestinationAccountRentLamports != 0 {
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
	plan.CreateDestinationAccount = request.DestinationAccountRentLamports > 0
	return plan, nil
}

func insertSolanaIntent(
	tx *gorm.DB, intentID uuid.UUID, execution Execution,
	plan TransferPlan, window BlockhashWindow, feeLamports, rentLamports int64,
) error {
	// Both amounts travel as decimal text and are cast by Postgres: a u64 above
	// MaxInt64 has no Go integer parameter type, and amount_lamports (bigint,
	// <= 1e18) and token_amount (numeric(78,0), <= u64 max) are bounded differently.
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
			signed_transaction_intent_id, withdrawal_id, project_id, blockchain_id,
			recent_blockhash, last_valid_block_height, signed_at_block_height,
			source_address, destination_address, amount_lamports, fee_lamports,
			token_mint, token_amount, source_token_account,
			destination_token_account, rent_lamports
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?::bigint, ?, ?, ?::numeric, ?, ?, ?)
	`, intentID, execution.Lease.WithdrawalID,
		execution.Lease.ProjectID, execution.Lease.BlockchainID,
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

// atomicAmount is the withdrawal in its asset's smallest unit across the full
// u64, which is what a Solana instruction carries and what
// solana_transaction_intents_token_amount_check admits; wider is refused, see Claim.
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
