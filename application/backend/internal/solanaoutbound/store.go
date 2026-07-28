package solanaoutbound

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"time"

	chainsolana "fiatless/internal/chainsync/solana"
	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNoWork        = errors.New("no Solana withdrawal is ready")
	ErrNotAdmitted   = errors.New("Solana withdrawal is not admitted for signing")
	ErrInvalidStore  = errors.New("invalid Solana outbound store")
	ErrSigningFailed = errors.New("Solana signing failed")
	ErrStateConflict = errors.New("Solana outbound state changed underneath the worker")
	// ErrStillLive means the signed transaction's blockhash has not aged out yet,
	// so nothing can be concluded. It is not an error condition — the next cycle
	// looks again.
	ErrStillLive = errors.New("Solana transaction can still be included")
)

const (
	serializer       = "solana-binary-v1"
	signerKeyVersion = "local-signer-v1"
	// maxBlockhashWindow mirrors migration 46 and Solana's own rule: a blockhash
	// is valid for 150 blocks. Stated here too so a misconfiguration fails in Go
	// with a readable message rather than as a constraint violation.
	maxBlockhashWindow = 150
	lamportDecimals    = 9
)

// TransferPlan is everything the signer needs. It carries no key and no database
// handle: signing is a pure function of the transfer and its blockhash.
type TransferPlan struct {
	From string
	To   string
	// Amount is in the ASSET'S OWN atomic unit — lamports when Mint is empty,
	// and the mint's own unit at Decimals otherwise. A token withdrawal of 2.5
	// USDC is 2500000, not 2500000000.
	//
	// UNSIGNED, and the full u64: that is the protocol's own width for both a
	// lamport amount and a token amount, and an SPL mint's decimals is a u8, so
	// nothing about a token's scale is bounded by what a lamport happens to need.
	Amount    uint64
	Blockhash string

	// Mint empty means native SOL. Everything below is the SPL case.
	Mint string
	// Decimals is the mint's own, and it goes into the instruction so the
	// cluster itself refuses a transfer whose scale disagrees with the mint.
	Decimals uint8
	// SourceTokenAccount and DestinationTokenAccount are the associated token
	// accounts of From and To. They are derived, not chosen, and the signer
	// re-derives them rather than trusting these — a token transfer names
	// ACCOUNTS, not owners, so a wrong one moves the right amount of the right
	// token to somebody else.
	SourceTokenAccount      string
	DestinationTokenAccount string
	// CreateDestinationAccount funds the destination's token account in this
	// same transaction. The instruction is idempotent: if the account appeared
	// between the check and inclusion it is a no-op instead of a failure that
	// would waste the whole blockhash window.
	CreateDestinationAccount bool
}

// Signer owns the account key.
type Signer interface {
	// Address is the base58 pubkey this lane sends from. It must match the
	// network's activated chain_signer_bindings row, compared EXACTLY — base58
	// is case significant.
	Address() string
	// Sign returns the base64 transaction and its base58 signature.
	Sign(plan TransferPlan) (encoded string, signature string, err error)
}

type Store struct{ db *gorm.DB }

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, ErrInvalidStore
	}
	return &Store{db: db}, nil
}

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

type Execution struct {
	Lease Lease
	// AmountAtomic is in the withdrawal ASSET's own unit: lamports for native
	// SOL, the mint's own unit for an SPL token. Unsigned and u64-wide, which is
	// the protocol's own range.
	AmountAtomic  uint64
	Amount        string
	AssetDecimals int
	// Mint is empty for a native withdrawal and the allowlisted mint otherwise.
	// It is what makes this an SPL execution; nothing else in this struct does.
	Mint               string
	NativeChainAssetID uuid.UUID
	NativeDecimals     int
	DestinationAddress string
	SourceAddress      string
}

type PreparedTransaction struct {
	WithdrawalID              uuid.UUID
	WithdrawalFencingToken    int64
	SignedTransactionIntentID uuid.UUID
	BroadcastAttemptID        uuid.UUID
	BroadcastAttemptToken     uuid.UUID
	PrincipalReservationID    uuid.UUID
	FeeReservationID          uuid.UUID
	// RentReservationID is nil unless this transaction funds a destination
	// token account.
	RentReservationID    *uuid.UUID
	TxHash               string
	Blockhash            string
	LastValidBlockHeight uint64
	FeeLamports          int64
	RentLamports         int64
	encoded              string
}

// EncodedTransaction is the exact base64 to submit. A retry must send it
// unchanged — re-encoding would risk a different serialisation of the same
// transaction, and the signature covers the bytes.
func (p PreparedTransaction) EncodedTransaction() string { return p.encoded }

// SigningRequest carries the network-derived values a signing needs.
type SigningRequest struct {
	// Window's blockhash and expiry come from one call, so they cannot describe
	// different moments.
	Window BlockhashWindow
	// FeeLamports is what the transaction will pay.
	FeeLamports int64
	ProviderID  string
	// DestinationAccountRentLamports is what this transaction must fund the
	// destination's associated token account with, as the node reported it, and
	// zero when the account already exists. Ignored for a native withdrawal.
	//
	// It is passed in rather than assumed because it is a live network value:
	// the rent-exempt minimum is a function of the cluster's own rent
	// parameters, and a constant compiled in here would fund the account short
	// the day they changed.
	DestinationAccountRentLamports int64
}

// Claim takes the next ready Solana withdrawal under a fenced lease.
//
// # Why a load failure does not roll the claim back
//
// The claim and the load share one transaction, so returning the load's error
// would undo the UPDATE that took the row — including its attempt_count
// increment. The withdrawal would go back to exactly the state it was claimed
// from, be claimed again on the very next cycle, fail again, and never exhaust:
// a poison row that errors forever and can starve every other withdrawal behind
// it. So an unloadable claim is PARKED instead — committed, counted, and put
// back in the queue behind a delay — which lets max_attempts do its job and the
// reaper finish the row terminally.
func (s *Store) Claim(
	ctx context.Context, owner string, networkIDs []uuid.UUID, leaseDuration time.Duration,
) (*Execution, error) {
	if s == nil || s.db == nil || ctx == nil || owner == "" ||
		len(networkIDs) == 0 || leaseDuration <= 0 {
		return nil, ErrInvalidStore
	}
	var (
		execution  *Execution
		unloadable error
	)
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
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
			   SET status = 'signing', next_attempt_at = NULL,
			       lease_owner = ?, lease_acquired_at = clock_timestamp(),
			       lease_expires_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
			       lease_fencing_token = target.lease_fencing_token + 1,
			       attempt_count = target.attempt_count + 1,
			       last_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE target.id = (
			       SELECT candidate.id
			         FROM withdrawals AS candidate
			         JOIN chain_runtime_identities AS runtime
			           ON runtime.blockchain_id = candidate.blockchain_id
			          AND runtime.namespace = 'solana'
			          AND runtime.activated_at <= clock_timestamp()
			        WHERE candidate.blockchain_id IN ?
			          AND candidate.status = 'queued'
			          AND (candidate.next_attempt_at IS NULL OR
			               candidate.next_attempt_at <= clock_timestamp())
			          AND candidate.attempt_count < candidate.max_attempts
			        ORDER BY candidate.created_at, candidate.id
			        FOR UPDATE SKIP LOCKED
			        LIMIT 1
			 )
			RETURNING target.id, target.project_id, target.blockchain_id,
			          target.chain_asset_id, target.lease_fencing_token,
			          target.attempt_count, target.lease_expires_at
		`, owner, leaseDuration.Microseconds(), networkIDs).Scan(&claimed)
		if result.Error != nil {
			return fmt.Errorf("claim Solana withdrawal: %w", result.Error)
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
			if parkErr := parkUnloadableClaim(tx, lease, leaseDuration); parkErr != nil {
				return parkErr
			}
			unloadable = err
			// Committed on purpose. See the note on Claim.
			return nil
		}
		execution = &loaded
		return nil
	})
	if err != nil {
		return nil, err
	}
	if unloadable != nil {
		return nil, unloadable
	}
	return execution, nil
}

// parkUnloadableClaim returns a counted claim to the queue behind a delay.
//
// The delay is the lease's own duration rather than a number invented here: the
// caller already chose it as how long one attempt on this row may occupy the
// lane, and "do not come back sooner than a whole attempt would have taken" is
// the same statement. `last_error` records why in a safe, non-secret code so an
// operator sees a stalled withdrawal for what it is instead of a silent one.
func parkUnloadableClaim(tx *gorm.DB, lease Lease, leaseDuration time.Duration) error {
	result := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'queued',
		       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_error = 'withdrawal_not_admitted_for_signing',
		       last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
	`, leaseDuration.Microseconds(), lease.WithdrawalID, lease.FencingToken)
	if result.Error != nil {
		return fmt.Errorf("park the unloadable Solana claim: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

// loadExecution re-reads the claimed withdrawal under its lease.
//
// Native SOL and SPL tokens. The amount is scaled by the WITHDRAWAL ASSET's own
// decimals, which is the whole difference between the two: 2.5 USDC is 2500000
// and 2.5 SOL is 2500000000, and scaling a token by 9 would send four hundred
// times the amount requested.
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
		// Through ingestion's own normaliser: the decoder matches a mint against
		// that spelling, and settlement joins on what it wrote.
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

// PrepareSignedTransaction signs one withdrawal and records the evidence.
func (s *Store) PrepareSignedTransaction(
	ctx context.Context, lease Lease, signer Signer, request SigningRequest,
) (PreparedTransaction, error) {
	if s == nil || s.db == nil || ctx == nil || signer == nil {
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

	var prepared PreparedTransaction
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		execution, err := loadExecution(tx, lease)
		if err != nil {
			return err
		}
		// Compared EXACTLY: base58 pubkeys are case significant.
		if signer.Address() != execution.SourceAddress {
			return fmt.Errorf("%w: signer %q is not the network's bound signer %q",
				ErrNotAdmitted, signer.Address(), execution.SourceAddress)
		}
		accounts, err := lockAccounts(tx, execution)
		if err != nil {
			return err
		}
		principalAccount, ok := accounts[execution.Lease.ChainAssetID]
		if !ok {
			return errors.New("active project principal asset account is unavailable")
		}
		feeAccount, ok := accounts[execution.NativeChainAssetID]
		if !ok {
			return errors.New("active project native fee account is unavailable")
		}

		plan, err := transferPlan(execution, window, request)
		if err != nil {
			return err
		}
		encoded, signature, err := signer.Sign(plan)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrSigningFailed, err)
		}
		if encoded == "" || signature == "" {
			return fmt.Errorf("%w: signer returned no transaction or signature", ErrSigningFailed)
		}
		// ONE normalisation, shared with ingestion. Solana reports signatures in
		// base58 and this database stores 0x-hex; a second implementation here
		// could drift and settlement would never match a send to its own
		// transaction.
		txHash, err := chainsolana.NormalizeSignature(signature)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrSigningFailed, err)
		}

		now, err := databaseTime(tx)
		if err != nil {
			return err
		}
		principal, err := ledger.ParseExactAmount(execution.Amount)
		if err != nil {
			return errors.New("invalid durable Solana withdrawal principal")
		}
		fee, err := ledger.ExactAmountFromAtomic(
			big.NewInt(request.FeeLamports), uint32(execution.NativeDecimals))
		if err != nil || fee.IsZero() {
			return errors.New("invalid durable Solana network fee")
		}

		prepared = PreparedTransaction{
			WithdrawalID:              execution.Lease.WithdrawalID,
			WithdrawalFencingToken:    execution.Lease.FencingToken,
			SignedTransactionIntentID: uuid.New(),
			BroadcastAttemptID:        uuid.New(), BroadcastAttemptToken: uuid.New(),
			PrincipalReservationID: uuid.New(), FeeReservationID: uuid.New(),
			TxHash: txHash, Blockhash: window.Blockhash,
			LastValidBlockHeight: window.LastValidBlockHeight,
			FeeLamports:          request.FeeLamports, encoded: encoded,
		}
		if plan.CreateDestinationAccount {
			prepared.RentLamports = request.DestinationAccountRentLamports
			rentReservationID := uuid.New()
			prepared.RentReservationID = &rentReservationID
		}

		// Release the previous attempt's ledger holds before taking this one's:
		// uq_withdrawal_reservations_active permits one active hold per purpose.
		// Releasing and re-taking inside this transaction means the balance is
		// never actually spendable to anyone else in between.
		if err := releasePriorLedgerHolds(tx, execution); err != nil {
			return err
		}
		if err := insertLedgerHold(tx, prepared.PrincipalReservationID, execution,
			principalAccount, "principal", execution.Lease.ChainAssetID, principal); err != nil {
			return err
		}
		if err := insertLedgerHold(tx, prepared.FeeReservationID, execution,
			feeAccount, "network_fee", execution.NativeChainAssetID, fee); err != nil {
			return err
		}
		// Rent is held like any other spend, not treated as an incidental. It is
		// four hundred times a signature fee, it leaves the treasury for good,
		// and without a hold two withdrawals opening two accounts can each
		// believe the same lamports are available.
		if prepared.RentReservationID != nil {
			rent, err := ledger.ExactAmountFromAtomic(
				big.NewInt(prepared.RentLamports), uint32(execution.NativeDecimals))
			if err != nil || rent.IsZero() {
				return errors.New("invalid durable Solana account rent")
			}
			if err := insertLedgerHold(tx, *prepared.RentReservationID, execution,
				feeAccount, "account_rent", execution.NativeChainAssetID, rent); err != nil {
				return err
			}
		}
		if err := insertSignedIntent(tx, prepared, execution, encoded, now); err != nil {
			return err
		}
		if err := insertSolanaIntent(tx, prepared, execution, plan, window); err != nil {
			return err
		}
		return insertBroadcastAttempt(tx, prepared, execution, request.ProviderID, now)
	})
	if err != nil {
		return PreparedTransaction{}, err
	}
	return prepared, nil
}

// transferPlan turns one admitted execution into the exact transfer to sign.
//
// The ATA decision lives here rather than in the worker because it decides a
// LEDGER fact as well as an instruction: a plan that creates the account takes a
// rent hold, and one that does not must not. Deriving the two from one value is
// what stops the transaction and the ledger from disagreeing about whether the
// treasury paid for an account.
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

func lockAccounts(tx *gorm.DB, execution Execution) (map[uuid.UUID]uuid.UUID, error) {
	type accountRow struct {
		ID           uuid.UUID `gorm:"column:id"`
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
	}
	var rows []accountRow
	assetIDs := []uuid.UUID{execution.Lease.ChainAssetID}
	if execution.NativeChainAssetID != execution.Lease.ChainAssetID {
		assetIDs = append(assetIDs, execution.NativeChainAssetID)
	}
	if err := tx.Raw(`
		SELECT id, chain_asset_id FROM project_asset_accounts
		 WHERE project_id = ? AND blockchain_id = ? AND chain_asset_id IN ?
		   AND status = 'active' AND status_reason_code IS NULL
		 ORDER BY id FOR UPDATE
	`, execution.Lease.ProjectID, execution.Lease.BlockchainID, assetIDs).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("lock Solana project asset accounts: %w", err)
	}
	accounts := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, row := range rows {
		accounts[row.ChainAssetID] = row.ID
	}
	return accounts, nil
}

func releasePriorLedgerHolds(tx *gorm.DB, execution Execution) error {
	return tx.Exec(`
		UPDATE withdrawal_reservations
		   SET status = 'released', release_reason_code = 'resigned_after_blockhash_expiry',
		       released_by = ?, terminal_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE withdrawal_id = ? AND status = 'active'
	`, execution.Lease.Owner, execution.Lease.WithdrawalID).Error
}

func insertLedgerHold(
	tx *gorm.DB, id uuid.UUID, execution Execution, accountID uuid.UUID,
	purpose string, assetID uuid.UUID, amount ledger.ExactAmount,
) error {
	result := tx.Exec(`
		INSERT INTO withdrawal_reservations (
			id, withdrawal_id, project_asset_account_id, project_id,
			blockchain_id, chain_asset_id, purpose, generation,
			amount, raw_amount, status, withdrawal_fencing_token,
			reservation_token, reserved_by
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, 'active', ?, ?, ?)
	`, id, execution.Lease.WithdrawalID, accountID, execution.Lease.ProjectID,
		execution.Lease.BlockchainID, assetID, purpose, execution.Lease.AttemptCount,
		amount.String(), amount.String(), execution.Lease.FencingToken,
		uuid.New(), execution.Lease.Owner)
	if result.Error != nil {
		return fmt.Errorf("persist Solana %s reservation: %w", purpose, result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("persist Solana %s reservation: no row inserted", purpose)
	}
	return nil
}

func insertSignedIntent(
	tx *gorm.DB, prepared PreparedTransaction, execution Execution,
	encoded string, signedAt time.Time,
) error {
	identity, err := json.Marshal(map[string]any{
		"kind":                    "solana_transfer",
		"recent_blockhash":        prepared.Blockhash,
		"last_valid_block_height": prepared.LastValidBlockHeight,
	})
	if err != nil {
		return errors.New("encode signed Solana protocol identity")
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return fmt.Errorf("%w: signer returned a non-base64 transaction: %v", ErrSigningFailed, err)
	}
	digest := sha256.Sum256(raw)
	result := tx.Exec(`
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, project_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes,
			signed_transaction_sha256, serializer, signer_key_reference,
			signer_key_version, signed_by, signed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'solana', ?::jsonb, ?, ?, ?, ?, ?, ?, ?, ?)
	`, prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.ProjectID, execution.Lease.BlockchainID,
		execution.Lease.ChainAssetID, execution.Lease.AttemptCount,
		execution.Lease.FencingToken, string(identity), prepared.TxHash,
		raw, digest[:], serializer,
		"local-chain-signer-binding-v1:"+execution.Lease.BlockchainID.String(),
		signerKeyVersion, execution.Lease.Owner, signedAt)
	if result.Error != nil {
		return fmt.Errorf("persist signed Solana intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist signed Solana intent: no row inserted")
	}
	return nil
}

func insertSolanaIntent(
	tx *gorm.DB, prepared PreparedTransaction, execution Execution,
	plan TransferPlan, window BlockhashWindow,
) error {
	// Both amounts travel as DECIMAL TEXT and are cast by Postgres. A u64 above
	// MaxInt64 has no Go integer parameter type the driver can send as a number,
	// and the two columns disagree about what fits anyway: amount_lamports is a
	// BIGINT bounded by migration 46 at 1e18 (well past the supply of SOL) while
	// token_amount is NUMERIC(78,0) admitting the whole u64. Casting lets each
	// column be its own referee instead of Go guessing on their behalf.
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
	`, prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.ProjectID, execution.Lease.BlockchainID,
		window.Blockhash, window.LastValidBlockHeight, window.CurrentHeight,
		execution.SourceAddress, execution.DestinationAddress,
		lamports, prepared.FeeLamports,
		mint, tokenAmount, source, destination, prepared.RentLamports)
	if result.Error != nil {
		return fmt.Errorf("persist Solana transaction intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist Solana transaction intent: no row inserted")
	}
	return nil
}

func insertBroadcastAttempt(
	tx *gorm.DB, prepared PreparedTransaction, execution Execution,
	providerID string, startedAt time.Time,
) error {
	result := tx.Exec(`
		INSERT INTO outbound_broadcast_attempts (
			id, attempt_token, signed_transaction_intent_id, withdrawal_id,
			blockchain_id, withdrawal_fencing_token, attempt_number,
			provider, status, safe_context, worker_id, started_at
		) VALUES (?, ?, ?, ?, ?, ?, 1, ?, 'started',
			'{"exact_persisted_bytes":true,"phase":"initial_send"}'::jsonb, ?, ?)
	`, prepared.BroadcastAttemptID, prepared.BroadcastAttemptToken,
		prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.BlockchainID, execution.Lease.FencingToken,
		providerID, execution.Lease.Owner, startedAt)
	if result.Error != nil {
		return fmt.Errorf("persist Solana broadcast attempt: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist Solana broadcast attempt: no row inserted")
	}
	return nil
}

// atomicAmount is the withdrawal in its asset's own smallest unit, across the
// whole range the protocol states.
//
// # Why the int64 ceiling this replaces was wrong
//
// It was justified with LAMPORT reasoning — a u64 of lamports is eighteen times
// the total supply of SOL, so no payment approaches half of it — and that
// reasoning is true and does not transfer to tokens. An SPL mint's decimals is a
// u8 and its supply is its own business, so a token's atomic unit is whatever
// the mint says; migration 59's own CHECK admits `token_amount <= u64max`
// precisely because that is the protocol's width. Go was therefore the narrower
// gate, refusing amounts the chain and this schema both accept.
//
// What is left refused is genuinely unrepresentable: a Solana instruction
// carries a u64 and nothing wider can be signed. That refusal is durable rather
// than a spin — see Claim.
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

func databaseTime(tx *gorm.DB) (time.Time, error) {
	var now time.Time
	if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		return time.Time{}, fmt.Errorf("read database time: %w", err)
	}
	return now.UTC(), nil
}
