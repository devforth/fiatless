package evmoutbound

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fiatless/internal/outbound"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"time"

	"fiatless/internal/dbclock"
	"fiatless/internal/ledger"
	"fiatless/pkg/blockchains/ethereum/utils/withdrawal"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

var (
	ErrInsufficientBalance = outbound.ErrInsufficientBalance
	ErrSigningFailed       = errors.New("local EVM transaction signing failed")
	// A sweep's fee at today's price is above the ceiling its amount was fixed under.
	ErrSweepFeeAboveCeiling = errors.New("the EVM sweep's fee is above its ceiling")

	providerIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)
)

type SignedAttemptEstimate struct {
	ObservedPendingNonce uint64
	// Required to adopt a pending nonce above the cursor: an account nonce at a block sunk below the followed reorg depth.
	SpentThrough          *AccountNonceAt
	ObservedBlockPosition *int64
	GasLimit              uint64
	LegacyGasPrice        *big.Int
	MaxPriorityFeePerGas  *big.Int
	MaxFeePerGas          *big.Int
	// An OP-stack network's L1 data and operator fee ceiling, held beside the gas; nil elsewhere.
	RollupFeeAtomic *big.Int
	ProviderID      string
}

type PreparedSignedAttempt struct {
	WithdrawalID           uuid.UUID
	WithdrawalFencingToken int64

	PrincipalReservationID    uuid.UUID
	PrincipalReservationToken uuid.UUID
	FeeReservationID          uuid.UUID
	FeeReservationToken       uuid.UUID
	PrincipalAmount           string
	PrincipalAmountAtomic     string
	MaximumFeeAmount          string
	MaximumFeeAtomic          string

	NonceStateID           uuid.UUID
	NonceAllocationID      uuid.UUID
	AllocationFencingToken int64
	Nonce                  uint64

	SignedTransactionIntentID uuid.UUID
	BroadcastAttemptID        uuid.UUID
	BroadcastAttemptToken     uuid.UUID
	ProviderID                string
	AttemptNumber             int
	TxHash                    string
	SignedTransactionSHA256   [sha256.Size]byte
	SignedAt                  time.Time
	BroadcastStartedAt        time.Time

	signedTransactionBytes []byte
}

func (attempt PreparedSignedAttempt) SignedTransactionBytes() []byte {
	return bytes.Clone(attempt.signedTransactionBytes)
}

type validatedSignedAttemptEstimate struct {
	observedPendingNonce  uint64
	spentThrough          *AccountNonceAt
	observedBlockPosition *int64
	gasLimit              uint64
	legacyGasPrice        *big.Int
	maxPriorityFeePerGas  *big.Int
	maxFeePerGas          *big.Int
	maximumFeeAtomic      *big.Int
	providerID            string
}

// One transaction: holds, nonce, signature, wire evidence and the first attempt. Never sends.
func (s *Store) PrepareSignedAttempt(
	ctx context.Context,
	lease Lease,
	signer withdrawal.TransactionSigner,
	estimate SignedAttemptEstimate,
) (PreparedSignedAttempt, error) {
	if err := validateLease(lease); err != nil {
		return PreparedSignedAttempt{}, err
	}
	validatedEstimate, err := validateSignedAttemptEstimate(estimate)
	if err != nil {
		return PreparedSignedAttempt{}, err
	}

	var prepared PreparedSignedAttempt
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		authoritativeLease, lockErr := lockLivePreparationLease(tx, lease)
		if lockErr != nil {
			return lockErr
		}
		execution, loadErr := loadExecution(tx, authoritativeLease)
		if loadErr != nil {
			return loadErr
		}
		if admissionErr := lockPreparationAdmission(tx, execution); admissionErr != nil {
			return admissionErr
		}

		principal, parseErr := ledger.ParseExactAmount(execution.Amount)
		if parseErr != nil {
			return errors.New("invalid durable EVM withdrawal principal")
		}
		maximumFee, feeErr := ledger.ExactAmountFromAtomic(
			validatedEstimate.maximumFeeAtomic,
			execution.NativeDecimals,
		)
		if feeErr != nil || maximumFee.IsZero() {
			return errors.New("invalid durable EVM maximum fee")
		}
		// The planner fixed a sweep's amount under this ceiling: past it, amount and fee may not both fit.
		if execution.Sweep() && validatedEstimate.maximumFeeAtomic.Cmp(execution.MaxFeeAtomic) > 0 {
			return ErrSweepFeeAboveCeiling
		}

		accounts, accountErr := lockPreparationAccounts(tx, execution)
		if accountErr != nil {
			return accountErr
		}
		principalAccountID, ok := accounts[execution.ChainAssetID]
		if !ok && !execution.Sweep() {
			return errors.New("active project principal asset account is unavailable")
		}
		feeAccountID, ok := accounts[execution.NativeChainAssetID]
		if !ok {
			return errors.New("active project native fee account is unavailable")
		}

		prepared = PreparedSignedAttempt{
			WithdrawalID:           execution.Lease.WithdrawalID,
			WithdrawalFencingToken: execution.Lease.FencingToken,
			FeeReservationID:       uuid.New(), FeeReservationToken: uuid.New(),
			MaximumFeeAmount: maximumFee.String(), MaximumFeeAtomic: validatedEstimate.maximumFeeAtomic.String(),
			NonceStateID: uuid.New(), NonceAllocationID: uuid.New(),
			SignedTransactionIntentID: uuid.New(),
			BroadcastAttemptID:        uuid.New(), BroadcastAttemptToken: uuid.New(),
			ProviderID: validatedEstimate.providerID, AttemptNumber: 1,
		}
		// A sweep's amount leaves a deposit address, not the ledger: it holds its fee alone.
		if !execution.Sweep() {
			prepared.PrincipalReservationID, prepared.PrincipalReservationToken = uuid.New(), uuid.New()
			prepared.PrincipalAmount, prepared.PrincipalAmountAtomic = principal.String(), execution.AmountAtomic
			if insertErr := insertPreparationReservation(
				tx, prepared.PrincipalReservationID, prepared.PrincipalReservationToken,
				execution, principalAccountID, "principal", principal,
			); insertErr != nil {
				return insertErr
			}
		}
		if insertErr := insertPreparationReservation(
			tx, prepared.FeeReservationID, prepared.FeeReservationToken,
			execution, feeAccountID, "network_fee", maximumFee,
		); insertErr != nil {
			return insertErr
		}

		nonceStateID, stateErr := upsertPreparationNonceState(
			tx, prepared.NonceStateID, execution, validatedEstimate,
		)
		if stateErr != nil {
			return stateErr
		}
		prepared.NonceStateID = nonceStateID
		nonce, allocationFence, allocationErr := insertPreparationNonceAllocation(
			tx, prepared.NonceAllocationID, nonceStateID, execution,
		)
		if allocationErr != nil {
			return allocationErr
		}
		prepared.Nonce = nonce
		prepared.AllocationFencingToken = allocationFence

		request, requestErr := signedBuilderRequest(execution, validatedEstimate, nonce)
		if requestErr != nil {
			return requestErr
		}
		signed, signingErr := BuildSignedTransaction(signer, request)
		if signingErr != nil {
			return ErrSigningFailed
		}
		// The row names its signer: a sweep its deposit address, every other kind the treasury.
		if signed.ProtocolIdentity().From != execution.Sender() {
			return ErrSigningFailed
		}
		identity, marshalErr := json.Marshal(signed.ProtocolIdentity())
		if marshalErr != nil {
			return errors.New("encode signed EVM protocol identity")
		}
		signedAt, clockErr := dbclock.Wall(tx)
		if clockErr != nil {
			return clockErr
		}
		if insertErr := insertPreparationSignedIntent(
			tx, prepared.SignedTransactionIntentID, execution,
			prepared.NonceAllocationID, signed, identity, signedAt,
		); insertErr != nil {
			return insertErr
		}
		if transitionErr := markPreparationNonceSigned(
			tx, prepared.NonceAllocationID, execution, signedAt,
		); transitionErr != nil {
			return transitionErr
		}

		startedAt, clockErr := dbclock.Wall(tx)
		if clockErr != nil {
			return clockErr
		}
		if insertErr := insertPreparationBroadcastAttempt(
			tx, prepared, execution, startedAt,
		); insertErr != nil {
			return insertErr
		}

		prepared.TxHash = signed.TxHash()
		prepared.SignedTransactionSHA256 = signed.SHA256()
		prepared.SignedAt = signedAt
		prepared.BroadcastStartedAt = startedAt
		prepared.signedTransactionBytes = signed.WireBytes()
		return nil
	})
	if err != nil {
		return PreparedSignedAttempt{}, normalizePreparationError(err)
	}
	prepared.signedTransactionBytes = bytes.Clone(prepared.signedTransactionBytes)
	return prepared, nil
}

func validateSignedAttemptEstimate(estimate SignedAttemptEstimate) (validatedSignedAttemptEstimate, error) {
	if estimate.GasLimit == 0 {
		return validatedSignedAttemptEstimate{}, errors.New("EVM gas limit must be positive")
	}
	if estimate.ObservedBlockPosition != nil && *estimate.ObservedBlockPosition < 0 {
		return validatedSignedAttemptEstimate{}, errors.New("EVM observed block position must not be negative")
	}
	if !providerIDPattern.MatchString(estimate.ProviderID) {
		return validatedSignedAttemptEstimate{}, errors.New("invalid safe EVM provider ID")
	}

	legacy := estimate.LegacyGasPrice != nil
	dynamicAny := estimate.MaxPriorityFeePerGas != nil || estimate.MaxFeePerGas != nil
	if legacy == dynamicAny {
		return validatedSignedAttemptEstimate{}, errors.New("exactly one EVM fee mode is required")
	}
	validated := validatedSignedAttemptEstimate{
		observedPendingNonce: estimate.ObservedPendingNonce,
		gasLimit:             estimate.GasLimit,
		providerID:           estimate.ProviderID,
	}
	if estimate.SpentThrough != nil {
		spent := *estimate.SpentThrough
		validated.spentThrough = &spent
	}
	if estimate.ObservedBlockPosition != nil {
		position := *estimate.ObservedBlockPosition
		validated.observedBlockPosition = &position
	}

	var maximumPrice *big.Int
	if legacy {
		if err := positiveUint256("gas price", estimate.LegacyGasPrice); err != nil {
			return validatedSignedAttemptEstimate{}, err
		}
		validated.legacyGasPrice = new(big.Int).Set(estimate.LegacyGasPrice)
		maximumPrice = validated.legacyGasPrice
	} else {
		if err := positiveUint256("maximum priority fee per gas", estimate.MaxPriorityFeePerGas); err != nil {
			return validatedSignedAttemptEstimate{}, err
		}
		if err := positiveUint256("maximum fee per gas", estimate.MaxFeePerGas); err != nil {
			return validatedSignedAttemptEstimate{}, err
		}
		if estimate.MaxFeePerGas.Cmp(estimate.MaxPriorityFeePerGas) < 0 {
			return validatedSignedAttemptEstimate{}, errors.New("maximum fee per gas must be at least the maximum priority fee per gas")
		}
		validated.maxPriorityFeePerGas = new(big.Int).Set(estimate.MaxPriorityFeePerGas)
		validated.maxFeePerGas = new(big.Int).Set(estimate.MaxFeePerGas)
		maximumPrice = validated.maxFeePerGas
	}
	validated.maximumFeeAtomic = new(big.Int).Mul(
		new(big.Int).SetUint64(estimate.GasLimit),
		maximumPrice,
	)
	if estimate.RollupFeeAtomic != nil {
		if estimate.RollupFeeAtomic.Sign() < 0 {
			return validatedSignedAttemptEstimate{}, errors.New("EVM rollup fee must not be negative")
		}
		validated.maximumFeeAtomic.Add(validated.maximumFeeAtomic, estimate.RollupFeeAtomic)
	}
	if validated.maximumFeeAtomic.Sign() <= 0 || validated.maximumFeeAtomic.BitLen() > 256 {
		return validatedSignedAttemptEstimate{}, errors.New("maximum EVM fee exceeds uint256")
	}
	return validated, nil
}

func lockLivePreparationLease(tx *gorm.DB, lease Lease) (Lease, error) {
	var row claimedLeaseRow
	result := tx.Raw(`
		SELECT id AS withdrawal_id, lease_owner, lease_fencing_token,
		       attempt_count, max_attempts, lease_acquired_at, lease_expires_at
		  FROM withdrawals
		 WHERE id = ?
		   AND status = 'signing'
		   AND lease_owner = ?
		   AND lease_fencing_token = ?
		   AND lease_expires_at > clock_timestamp()
		 FOR UPDATE
	`, lease.WithdrawalID, lease.Owner, lease.FencingToken).Scan(&row)
	if result.Error != nil {
		return Lease{}, fmt.Errorf("lock live EVM preparation lease: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.WithdrawalID == uuid.Nil {
		return Lease{}, ErrLeaseLost
	}
	return row.lease(), nil
}

// Locks whatever the status, so a freeze since the claim reads as one and not as a missing account. By id, as the send
// gate locks them: a sweep prepares beside a payout's send on the same accounts.
func lockPreparationAccounts(tx *gorm.DB, execution Execution) (map[uuid.UUID]uuid.UUID, error) {
	type accountRow struct {
		ID           uuid.UUID `gorm:"column:id"`
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
		Status       string    `gorm:"column:status"`
	}
	var rows []accountRow
	result := tx.Raw(`
		SELECT id, chain_asset_id, status
		  FROM project_asset_accounts
		 WHERE blockchain_id = ?
		   AND chain_asset_id IN (?, ?)
		 ORDER BY id
		 FOR UPDATE
	`, execution.BlockchainID,
		execution.ChainAssetID, execution.NativeChainAssetID).Scan(&rows)
	if result.Error != nil {
		return nil, fmt.Errorf("lock EVM preparation asset accounts: %w", result.Error)
	}
	accounts := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, row := range rows {
		switch row.Status {
		case "active":
			accounts[row.ChainAssetID] = row.ID
		case "frozen":
			return nil, outbound.ErrAccountFrozen
		}
	}
	return accounts, nil
}

func lockPreparationAdmission(tx *gorm.DB, execution Execution) error {
	checkpoint, err := lockCaughtUpCanonicalCheckpoint(tx, execution.BlockchainID)
	if err != nil {
		return err
	}
	var row struct {
		WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
	}
	result := tx.Raw(`
		SELECT withdrawal.id AS withdrawal_id
		  FROM withdrawals AS withdrawal
		  JOIN blockchains AS blockchain
		    ON blockchain.id = withdrawal.blockchain_id
		  JOIN chains AS configured_chain
		    ON configured_chain.id = blockchain.chain_id
		   AND configured_chain.is_active
		  JOIN chain_assets AS asset
		    ON asset.id = withdrawal.chain_asset_id
		   AND asset.blockchain_id = withdrawal.blockchain_id
		  JOIN chain_asset_states AS asset_state
		    ON asset_state.chain_asset_id = asset.id
		   AND asset_state.blockchain_id = asset.blockchain_id
		   AND asset_state.state = 'active'
		   AND CASE WHEN withdrawal.kind = 'sweep' THEN asset_state.sweep_enabled
		            ELSE asset_state.withdraw_enabled END
		   AND asset_state.allowlist_revision >= withdrawal.allowlist_revision
		  JOIN chain_assets AS native_asset
		    ON native_asset.blockchain_id = withdrawal.blockchain_id
		   AND native_asset.coin_id = configured_chain.native_coin_id
		   AND native_asset.standard = 'native'
		  JOIN chain_asset_states AS native_state
		    ON native_state.chain_asset_id = native_asset.id
		   AND native_state.blockchain_id = native_asset.blockchain_id
		   AND native_state.state = 'active'
		   AND (withdrawal.kind = 'sweep' OR native_state.withdraw_enabled)
		   AND native_state.allowlist_revision >= withdrawal.allowlist_revision
		 WHERE withdrawal.id = ?
		   AND withdrawal.blockchain_id = ?
		   AND withdrawal.chain_asset_id = ?
		   AND withdrawal.status = 'signing'
		   AND withdrawal.lease_owner = ?
		   AND withdrawal.lease_fencing_token = ?
		   AND withdrawal.lease_expires_at > clock_timestamp()
		   AND withdrawal.allowlist_revision <= ?
		 FOR SHARE OF configured_chain, asset_state, native_state
	`, execution.Lease.WithdrawalID, execution.BlockchainID,
		execution.ChainAssetID, execution.Lease.Owner, execution.Lease.FencingToken,
		checkpoint.Revision).Scan(&row)
	if result.Error != nil {
		return fmt.Errorf("lock current EVM preparation admission: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.WithdrawalID != execution.Lease.WithdrawalID {
		return ErrLeaseLost
	}
	if execution.Sweep() {
		// After the asset's state, the order the policy doors lock them in: a sweep signs only while its policy stands.
		var policies int64
		if err := tx.Raw(`
			SELECT count(*) FROM (
			    SELECT 1 FROM chain_sweep_policies WHERE chain_asset_id = ? AND blockchain_id = ? FOR SHARE) AS held`,
			execution.ChainAssetID, execution.BlockchainID).Scan(&policies).Error; err != nil {
			return fmt.Errorf("hold the EVM sweep's policy: %w", err)
		}
		if policies != 1 {
			return ErrLeaseLost
		}
	}
	var addressLaneBusy bool
	if err := tx.Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM active_evm_address_lanes AS lane
			 WHERE lane.blockchain_id = ?
			   AND lane.address = ?
			   AND (lane.owner_kind <> 'withdrawal' OR lane.owner_id <> ?)
		)
	`, execution.BlockchainID, execution.Sender(),
		execution.Lease.WithdrawalID).Scan(&addressLaneBusy).Error; err != nil {
		return fmt.Errorf("verify EVM preparation address lane: %w", err)
	}
	if addressLaneBusy {
		return ErrLeaseLost
	}
	return nil
}

func insertPreparationReservation(
	tx *gorm.DB,
	id, token uuid.UUID,
	execution Execution,
	accountID uuid.UUID,
	purpose string,
	amount ledger.ExactAmount,
) error {
	result := tx.Exec(`
		INSERT INTO withdrawal_reservations (
			id, withdrawal_id, project_asset_account_id,
			blockchain_id, chain_asset_id, purpose, generation,
			amount, raw_amount, status, withdrawal_fencing_token,
			reservation_token, reserved_by
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, 'active', ?, ?, ?)
	`, id, execution.Lease.WithdrawalID, accountID,
		execution.BlockchainID, mapReservationAsset(execution, purpose), purpose,
		execution.Lease.AttemptCount, amount.String(), amount.String(),
		execution.Lease.FencingToken, token, execution.Lease.Owner)
	if result.Error != nil {
		return fmt.Errorf("persist EVM %s reservation: %w", purpose, result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("persist EVM %s reservation: no row inserted", purpose)
	}
	return nil
}

func mapReservationAsset(execution Execution, purpose string) uuid.UUID {
	if purpose == "principal" {
		return execution.ChainAssetID
	}
	return execution.NativeChainAssetID
}

func upsertPreparationNonceState(
	tx *gorm.DB,
	newID uuid.UUID,
	execution Execution,
	estimate validatedSignedAttemptEstimate,
) (uuid.UUID, error) {
	var cursor struct {
		NextNonce string `gorm:"column:next_nonce"`
	}
	locked := tx.Raw(`
		SELECT next_nonce::text AS next_nonce FROM evm_account_nonce_states
		 WHERE blockchain_id = ? AND address = ?
		 FOR UPDATE`, execution.BlockchainID, execution.Sender()).Scan(&cursor)
	if locked.Error != nil {
		return uuid.Nil, fmt.Errorf("lock the EVM nonce cursor: %w", locked.Error)
	}
	// Before its first allocation the gateway has signed nothing at this address.
	next := uint64(0)
	if locked.RowsAffected == 1 {
		parsed, err := strconv.ParseUint(cursor.NextNonce, 10, 64)
		if err != nil {
			return uuid.Nil, errors.New("invalid EVM nonce cursor")
		}
		next = parsed
	}
	if estimate.observedPendingNonce > next {
		if err := ProveOutOfBandNonceSpent(tx, execution.BlockchainID, execution.Sender(),
			estimate.observedPendingNonce, estimate.spentThrough, estimate.providerID, execution.Lease.Owner); err != nil {
			return uuid.Nil, err
		}
	}
	// Under the lock too: an answer kept since the gate read, showing the nonce to sign at taken, refuses it.
	taken, err := KeptAnswerPast(tx, execution.BlockchainID, execution.Sender(),
		max(next, estimate.observedPendingNonce))
	if err != nil {
		return uuid.Nil, err
	}
	if taken != nil {
		return uuid.Nil, ErrNonceDrift
	}
	var row struct {
		StateID uuid.UUID `gorm:"column:state_id"`
	}
	result := tx.Raw(`
		INSERT INTO evm_account_nonce_states (
			id, blockchain_id, address, next_nonce, observed_pending_nonce,
			observed_at, observed_block_position, version, metadata
		) VALUES (?, ?, ?, ?::numeric, ?::numeric, clock_timestamp(), ?, 0,
		          jsonb_build_object(
		              'source', 'eth_getTransactionCount',
		              'block_parameter', 'pending',
		              'provider_id', ?::text
		          ))
		ON CONFLICT (blockchain_id, address) DO UPDATE
		   SET next_nonce = GREATEST(
		           evm_account_nonce_states.next_nonce,
		           EXCLUDED.observed_pending_nonce
		       ),
		       observed_pending_nonce = GREATEST(
		           evm_account_nonce_states.observed_pending_nonce,
		           EXCLUDED.observed_pending_nonce
		       ),
		       observed_at = EXCLUDED.observed_at,
		       observed_block_position = CASE
		           WHEN EXCLUDED.observed_block_position IS NULL
		               THEN evm_account_nonce_states.observed_block_position
		           WHEN evm_account_nonce_states.observed_block_position IS NULL
		               THEN EXCLUDED.observed_block_position
		           ELSE GREATEST(
		               evm_account_nonce_states.observed_block_position,
		               EXCLUDED.observed_block_position
		           )
		       END,
		       version = evm_account_nonce_states.version + 1,
		       metadata = EXCLUDED.metadata,
		       updated_at = clock_timestamp()
		RETURNING id AS state_id
	`, newID, execution.BlockchainID, execution.Sender(),
		strconv.FormatUint(estimate.observedPendingNonce, 10),
		strconv.FormatUint(estimate.observedPendingNonce, 10),
		estimate.observedBlockPosition, estimate.providerID).Scan(&row)
	if result.Error != nil {
		return uuid.Nil, fmt.Errorf("persist conservative EVM pending nonce observation: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.StateID == uuid.Nil {
		return uuid.Nil, errors.New("persist conservative EVM pending nonce observation: no row returned")
	}
	return row.StateID, nil
}

// A pending nonce above the cursor is a transaction the gateway did not sign, or a bad answer. Adopting it unproven
// signs above a nonce nothing may ever fill, so it is adopted only on the gate's answer that equals it (one above it
// means the chain took it), at a block still canonical and sunk below the followed reorg depth; that answer is kept as
// the proof. The payout lane and the sweep lane's gas top-ups both adopt on it.
func ProveOutOfBandNonceSpent(
	tx *gorm.DB, blockchainID uuid.UUID, address string, pending uint64, spent *AccountNonceAt, provider, observer string,
) error {
	if spent == nil || spent.ReorgDepth == 0 || spent.Nonce != pending {
		return ErrNonceDrift
	}
	var eligible bool
	if err := tx.Raw(`
		SELECT EXISTS (
			SELECT 1 FROM chain_blocks
			 WHERE id = ? AND blockchain_id = ? AND position = ? AND block_hash = ? AND status = 'canonical'
			   AND position <= evm_nonce_proof_position(blockchain_id, ?::bigint))`,
		spent.BlockID, blockchainID, spent.BlockPosition, spent.BlockHash,
		int64(spent.ReorgDepth)).Scan(&eligible).Error; err != nil {
		return fmt.Errorf("check the EVM nonce proof block: %w", err)
	}
	if !eligible {
		return ErrNonceDrift
	}
	return RecordNonceConsumption(tx, ConsumedNonceCheck{
		BlockchainID: blockchainID, Address: address, Nonce: strconv.FormatUint(pending-1, 10),
		BlockID: spent.BlockID, BlockPosition: spent.BlockPosition, BlockHash: spent.BlockHash,
		ReorgDepth: spent.ReorgDepth,
	}, spent.Nonce, provider, observer)
}

func insertPreparationNonceAllocation(
	tx *gorm.DB,
	id, stateID uuid.UUID,
	execution Execution,
) (uint64, int64, error) {
	var row struct {
		Nonce string `gorm:"column:nonce"`
		Fence int64  `gorm:"column:allocation_fencing_token"`
	}
	result := tx.Raw(`
		INSERT INTO evm_nonce_allocations (
			id, nonce_state_id, blockchain_id, address, withdrawal_id,
			generation, nonce, allocation_fencing_token,
			withdrawal_fencing_token, allocated_by, status, metadata
		) VALUES (?, ?, ?, ?, ?, ?, 0, 1, ?, ?, 'allocated',
		          '{"source":"prepared_signed_attempt_v1"}'::jsonb)
		RETURNING nonce::text AS nonce, allocation_fencing_token
	`, id, stateID, execution.BlockchainID, execution.Sender(),
		execution.Lease.WithdrawalID, execution.Lease.AttemptCount,
		execution.Lease.FencingToken, execution.Lease.Owner).Scan(&row)
	if result.Error != nil {
		return 0, 0, fmt.Errorf("persist fenced EVM nonce allocation: %w", result.Error)
	}
	nonce, parseErr := strconv.ParseUint(row.Nonce, 10, 64)
	if result.RowsAffected != 1 || parseErr != nil || row.Fence <= 0 {
		return 0, 0, errors.New("persist fenced EVM nonce allocation: invalid row returned")
	}
	return nonce, row.Fence, nil
}

func signedBuilderRequest(
	execution Execution,
	estimate validatedSignedAttemptEstimate,
	nonce uint64,
) (Request, error) {
	chainID, ok := new(big.Int).SetString(execution.RuntimeReference, 10)
	if !ok {
		return Request{}, errors.New("invalid durable EVM chain ID")
	}
	amount, ok := new(big.Int).SetString(execution.AmountAtomic, 10)
	if !ok {
		return Request{}, errors.New("invalid durable EVM atomic principal")
	}
	request := Request{
		ChainID: chainID, Nonce: nonce, Destination: execution.DestinationAddress,
		AmountAtomic: amount, GasLimit: estimate.gasLimit,
		AssetContract: execution.AssetContract,
	}
	if estimate.legacyGasPrice != nil {
		request.LegacyFee = &LegacyFee{GasPrice: new(big.Int).Set(estimate.legacyGasPrice)}
	} else {
		request.EIP1559Fee = &EIP1559Fee{
			MaxPriorityFeePerGas: new(big.Int).Set(estimate.maxPriorityFeePerGas),
			MaxFeePerGas:         new(big.Int).Set(estimate.maxFeePerGas),
		}
	}
	return request, nil
}

func insertPreparationSignedIntent(
	tx *gorm.DB,
	id uuid.UUID,
	execution Execution,
	allocationID uuid.UUID,
	signed SignedTransaction,
	identity []byte,
	signedAt time.Time,
) error {
	digest := signed.SHA256()
	result := tx.Exec(`
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, evm_nonce_allocation_id, tx_hash,
			signed_transaction_bytes, signed_transaction_sha256,
			signer_key_reference, signed_by, signed_at
		) VALUES (?, ?, ?, ?, ?, ?, 'evm', ?::jsonb, ?, ?, ?, ?, ?, ?, ?)
	`, id, execution.Lease.WithdrawalID,
		execution.BlockchainID, execution.ChainAssetID, execution.Lease.AttemptCount,
		execution.Lease.FencingToken, string(identity), allocationID,
		signed.TxHash(), signed.WireBytes(), digest[:],
		execution.KeyReference(), execution.Lease.Owner, signedAt)
	if result.Error != nil {
		return fmt.Errorf("persist immutable signed EVM transaction intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist immutable signed EVM transaction intent: no row inserted")
	}
	return nil
}

func markPreparationNonceSigned(
	tx *gorm.DB,
	allocationID uuid.UUID,
	execution Execution,
	signedAt time.Time,
) error {
	result := tx.Exec(`
		UPDATE evm_nonce_allocations
		   SET status = 'signed', signed_at = ?, updated_at = ?
		 WHERE id = ?
		   AND withdrawal_id = ?
		   AND blockchain_id = ?
		   AND withdrawal_fencing_token = ?
		   AND allocated_by = ?
		   AND status = 'allocated'
	`, signedAt, signedAt, allocationID, execution.Lease.WithdrawalID,
		execution.BlockchainID, execution.Lease.FencingToken, execution.Lease.Owner)
	if result.Error != nil {
		return fmt.Errorf("mark EVM nonce allocation signed: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrLeaseLost
	}
	return nil
}

func insertPreparationBroadcastAttempt(
	tx *gorm.DB,
	prepared PreparedSignedAttempt,
	execution Execution,
	startedAt time.Time,
) error {
	result := tx.Exec(`
		INSERT INTO outbound_broadcast_attempts (
			id, signed_transaction_intent_id, withdrawal_id, blockchain_id,
			attempt_number, attempt_token, withdrawal_fencing_token,
			provider, worker_id, status, safe_context, started_at
		)
		SELECT ?, ?, withdrawal.id, withdrawal.blockchain_id,
		       1, ?, withdrawal.lease_fencing_token,
		       ?, withdrawal.lease_owner, 'started',
		       '{"exact_persisted_bytes":true,"phase":"prepared_for_send"}'::jsonb, ?
		  FROM withdrawals AS withdrawal
		 WHERE withdrawal.id = ?
		   AND withdrawal.blockchain_id = ?
		   AND withdrawal.status = 'signing'
		   AND withdrawal.lease_owner = ?
		   AND withdrawal.lease_fencing_token = ?
		   AND withdrawal.lease_expires_at > clock_timestamp()
	`, prepared.BroadcastAttemptID, prepared.SignedTransactionIntentID,
		prepared.BroadcastAttemptToken, prepared.ProviderID, startedAt,
		execution.Lease.WithdrawalID, execution.BlockchainID,
		execution.Lease.Owner, execution.Lease.FencingToken)
	if result.Error != nil {
		return fmt.Errorf("persist initial EVM broadcast attempt: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrLeaseLost
	}
	return nil
}

func normalizePreparationError(err error) error {
	if errors.Is(err, ErrLeaseLost) || errors.Is(err, ErrSigningFailed) {
		return err
	}
	var databaseError *pgconn.PgError
	if errors.As(err, &databaseError) {
		if databaseError.Code == "40001" {
			return ErrLeaseLost
		}
	}
	if outbound.IsInsufficientBalance(err) {
		return ErrInsufficientBalance
	}
	// The scanner fell past the count between the send gate and the reservation guard: refunded back-pressure.
	if outbound.IsCheckpointUnavailable(err) {
		return ErrCanonicalCheckpointUnavailable
	}
	return err
}
