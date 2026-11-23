package evmsweep

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/solanaoutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Locks session, item, execution in ClaimPreparation's order; both keys and the node are read before it.
func (s *ExecutionStore) PrepareSolanaSignedAttempt(
	ctx context.Context,
	lease PreparationLease,
	network SolanaPlanningNetwork,
) (*PreparedSweepAttempt, error) {
	if s == nil || s.db == nil || ctx == nil || !validPreparationLease(lease) {
		return nil, errors.New("invalid Solana sweep signed preparation")
	}
	if nilInterface(s.solanaResolver) {
		return nil, errors.New("Solana sweep preparation requires a Solana signer resolver")
	}
	if lease.BlockchainID != network.blockchainID || nilInterface(network.node) {
		return nil, errors.New("Solana sweep preparation network does not match the lease")
	}
	ids, ok := deriveExecutionIDs(lease.ItemID, lease.PlanID, lease.PlanLegID)
	if !ok || ids.ExecutionID != lease.ExecutionID {
		return nil, ErrExecutionConflict
	}

	// Preflight only, not authoritative: the transaction below re-proves both under locks.
	live, err := s.leaseIsLive(ctx, lease)
	if err != nil {
		return nil, normalizeExecutionError(err)
	}
	if !live {
		return nil, ErrExecutionLeaseLost
	}
	signedAlready, err := s.hasSignedIntent(ctx, lease)
	if err != nil {
		return nil, normalizeExecutionError(err)
	}

	var sourceIdentity, treasuryIdentity SourceSignerIdentity
	var source, treasury ResolvedSolanaSourceSigner
	var window solanaoutbound.BlockhashWindow
	if !signedAlready {
		sourceIdentity, err = s.loadCustodyIdentity(ctx, lease)
		if err != nil {
			return nil, normalizeExecutionError(err)
		}
		treasuryIdentity, err = s.loadSolanaTreasuryIdentity(ctx, lease)
		if err != nil {
			return nil, normalizeExecutionError(err)
		}
		if sourceIdentity.SourceAddress == treasuryIdentity.SourceAddress {
			return nil, ErrCustodyIdentity
		}
		source, err = s.solanaResolver.ResolveSolanaSourceSigner(ctx, sourceIdentity)
		if err != nil {
			return nil, normalizeExecutionError(err)
		}
		treasury, err = s.solanaResolver.ResolveSolanaSourceSigner(ctx, treasuryIdentity)
		if err != nil {
			return nil, normalizeExecutionError(err)
		}
		// Our scanner's newest block, never the node's expiry: back-pressure until it holds one.
		window, err = solanaoutbound.ScannedWindow(ctx, s.db, lease.BlockchainID)
		if err != nil {
			return nil, normalizeExecutionError(fmt.Errorf("%w: %w", ErrCheckpointUnavailable, err))
		}
		if err := validSolanaBlockhashWindow(window); err != nil {
			return nil, err
		}
	}

	var attempt PreparedSweepAttempt
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		session, err := lockReservationSessionForItem(tx, lease.ItemID)
		if err != nil {
			return err
		}
		if session.SessionID != lease.SessionID ||
			session.Status != models.EVMSweepSessionStatusPlanned {
			return ErrExecutionLeaseLost
		}
		authority, err := lockPreparationAuthority(
			tx, s.policies.current(), lease, session, sourceIdentity, signedAlready,
		)
		if err != nil {
			return err
		}
		if err := lockOwnedPreparationLane(
			tx, authority.Item.BlockchainID, authority.Execution.SourceAddress,
			authority.Item.ItemID,
		); err != nil {
			return err
		}

		replayed, found, err := loadPersistedSolanaSweepAttempt(
			tx, lease, ids, authority.Execution.SourceAddress,
		)
		if err != nil {
			return err
		}
		if found {
			attempt = replayed
			return nil
		}
		if signedAlready {
			// Evidence vanished under locks: never sign without keys resolved for these identities; retry.
			return ErrExecutionUnavailable
		}
		now, err := loadPlanningDatabaseTime(tx)
		if err != nil {
			return err
		}
		if err := validateFreshPreparationPlan(tx, session, authority, now); err != nil {
			return err
		}
		// Re-derived under locks and compared whole: lockPreparationAuthority checks only the leg's own role.
		lockedTreasury, err := authority.Custody.identity(
			session.BlockchainID, SignerRoleTreasury,
		)
		if err != nil {
			return err
		}
		if lockedTreasury != treasuryIdentity {
			return ErrCustodyIdentity
		}

		plan, err := solanaSweepPlan(authority, source, treasury, window)
		if err != nil {
			return err
		}
		signed, err := solanaoutbound.BuildSignedSweep(
			treasury.signerFor(), source.signerFor(), plan,
		)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrExecutionSigning, err)
		}
		evidence, err := persistSolanaSignedAttempt(
			tx, ids, lease, authority.Execution, SolanaSigningInput{
				Signed:             signed,
				MaximumFeeLamports: solanaLegMaximumFeeLamports(authority.Evidence),
				KeyReference:       source.SignerKeyReference(),
				KeyVersion:         source.SignerKeyVersion(),
				ProviderID:         network.provider,
			},
		)
		if err != nil {
			return err
		}
		attempt = PreparedSweepAttempt{
			ExecutionID:             lease.ExecutionID,
			ExecutionFencingToken:   lease.FencingToken,
			NonceStateID:            evidence.NonceStateID,
			NonceAllocationID:       ids.NonceAllocationID,
			AllocationFencingToken:  evidence.AllocationFencingToken,
			SignedIntentID:          ids.SignedIntentID,
			BroadcastAttemptID:      ids.BroadcastAttemptID,
			BroadcastAttemptToken:   ids.BroadcastAttemptToken,
			AttemptNumber:           1,
			ProviderID:              network.provider,
			TxHash:                  signed.TxHash(),
			SignedTransactionSHA256: signed.SHA256(),
			signedTransactionBytes:  signed.WireBytes(),
			SignerKeyReference:      source.SignerKeyReference(),
			SignerKeyVersion:        source.SignerKeyVersion(),
			SignedAt:                evidence.SignedAt,
			BroadcastStartedAt:      evidence.SignedAt,
		}
		return nil
	})
	if err != nil {
		return nil, normalizeExecutionError(err)
	}
	return &attempt, nil
}

func (s *ExecutionStore) loadSolanaTreasuryIdentity(
	ctx context.Context,
	lease PreparationLease,
) (SourceSignerIdentity, error) {
	custody, err := readExecutionCustody(
		s.db.WithContext(ctx), lease.ItemID, lease.SessionID,
		lease.BlockchainID, lease.ChainAssetID, false,
	)
	if err != nil {
		return SourceSignerIdentity{}, err
	}
	return custody.identity(lease.BlockchainID, SignerRoleTreasury)
}

func validSolanaBlockhashWindow(window solanaoutbound.BlockhashWindow) error {
	if window.Blockhash == "" || window.LastValidBlockHeight == 0 ||
		window.CurrentHeight == 0 {
		return fmt.Errorf(
			"%w: the Solana node returned an incomplete blockhash window",
			ErrExecutionSigning,
		)
	}
	if window.LastValidBlockHeight <= window.CurrentHeight {
		return fmt.Errorf(
			"%w: the Solana blockhash horizon %d is not ahead of the current height %d",
			ErrExecutionSigning, window.LastValidBlockHeight, window.CurrentHeight,
		)
	}
	return nil
}

// Every value comes from a locked row, never from the caller.
func solanaSweepPlan(
	authority preparationAuthority,
	source ResolvedSolanaSourceSigner,
	treasury ResolvedSolanaSourceSigner,
	window solanaoutbound.BlockhashWindow,
) (solanaoutbound.SweepPlan, error) {
	// Re-proved against the locked row: the builder takes the authority from the signer.
	if source.Address() != authority.Execution.SourceAddress {
		return solanaoutbound.SweepPlan{}, ErrCustodyIdentity
	}
	// The fee payer is the destination (the treasury); a mismatch means the payer is not the payee.
	if treasury.Address() != authority.Execution.DestinationAddress {
		return solanaoutbound.SweepPlan{}, ErrCustodyIdentity
	}

	plan := solanaoutbound.SweepPlan{
		Treasury:             treasury.Address(),
		Source:               source.Address(),
		Blockhash:            window.Blockhash,
		LastValidBlockHeight: window.LastValidBlockHeight,
	}

	if authority.Evidence.erc20Plan != nil {
		return solanaSPLSweepPlan(authority, plan)
	}
	native := authority.Evidence.nativePlan
	if native == nil {
		return solanaoutbound.SweepPlan{}, fmt.Errorf(
			"%w: Solana sweep signing has neither a native nor an SPL plan",
			ErrExecutionConflict,
		)
	}
	if native.Outcome != models.EVMSweepNativePlanOutcomeTransfer {
		return solanaoutbound.SweepPlan{}, fmt.Errorf(
			"%w: a %s Solana plan has nothing to sign", ErrExecutionConflict, native.Outcome,
		)
	}
	if authority.Execution.DestinationAddress != native.DestinationAddress {
		return solanaoutbound.SweepPlan{}, ErrExecutionConflict
	}
	amount, err := solanaLamportAmount(native.AmountAtomic.Coefficient())
	if err != nil {
		return solanaoutbound.SweepPlan{}, err
	}
	plan.Amount = amount
	return plan, nil
}

// Amount and scale come from the priced calldata, not the plan's columns, then cross-checked.
func solanaSPLSweepPlan(
	authority preparationAuthority,
	plan solanaoutbound.SweepPlan,
) (solanaoutbound.SweepPlan, error) {
	tokenPlan, leg := authority.Evidence.erc20Plan, authority.Evidence.erc20Leg
	if tokenPlan == nil || leg == nil {
		return solanaoutbound.SweepPlan{}, fmt.Errorf(
			"%w: an SPL sweep leg has no plan or no leg evidence", ErrExecutionConflict,
		)
	}
	if tokenPlan.Outcome != models.EVMSweepERC20PlanOutcomeTransfer {
		return solanaoutbound.SweepPlan{}, fmt.Errorf(
			"%w: a %s SPL plan has nothing to sign", ErrExecutionConflict, tokenPlan.Outcome,
		)
	}
	if leg.ERC20PlanID != tokenPlan.ID || leg.BlockchainID != tokenPlan.BlockchainID {
		return solanaoutbound.SweepPlan{}, ErrExecutionConflict
	}
	if leg.Kind != models.EVMSweepERC20PlanLegKindTokenTransfer {
		return solanaoutbound.SweepPlan{}, fmt.Errorf(
			"%w: a Solana consolidation has no %s leg", ErrExecutionConflict, leg.Kind,
		)
	}
	if leg.FeeMode != solanaLamportsFeeMode {
		return solanaoutbound.SweepPlan{}, fmt.Errorf(
			"%w: an SPL sweep leg priced as %s cannot be signed for Solana",
			ErrExecutionConflict, leg.FeeMode,
		)
	}
	if !leg.ValueAtomic.IsZero() {
		return solanaoutbound.SweepPlan{}, fmt.Errorf(
			"%w: an SPL sweep leg carries native value", ErrExecutionConflict,
		)
	}
	if authority.Execution.SourceAddress != leg.FromAddress ||
		leg.ToAddress != tokenPlan.TokenContractAddress ||
		authority.Execution.DestinationAddress != tokenPlan.TreasuryAddress {
		return solanaoutbound.SweepPlan{}, ErrExecutionConflict
	}

	amount, decimals, err := decodeSolanaSPLTransferData(leg.Calldata)
	if err != nil {
		return solanaoutbound.SweepPlan{}, err
	}
	stored := tokenPlan.TokenAmountAtomic.Coefficient()
	if stored == nil || !stored.IsUint64() || stored.Uint64() != amount {
		return solanaoutbound.SweepPlan{}, fmt.Errorf(
			"%w: the SPL leg's instruction does not encode its plan's amount",
			ErrExecutionConflict,
		)
	}
	plan.Mint = tokenPlan.TokenContractAddress
	plan.Amount = amount
	plan.Decimals = decimals
	return plan, nil
}

// Must re-encode to the same bytes: field reads alone would accept a burn whose amount still parses.
func decodeSolanaSPLTransferData(data []byte) (uint64, uint8, error) {
	if len(data) != solanaoutbound.SPLTransferInstructionDataLength {
		return 0, 0, fmt.Errorf(
			"%w: an SPL sweep leg carries %d bytes of instruction data, want %d",
			ErrExecutionConflict, len(data),
			solanaoutbound.SPLTransferInstructionDataLength,
		)
	}
	// Layout: discriminator byte, little-endian u64 amount, decimals byte.
	amount := binary.LittleEndian.Uint64(data[1:9])
	decimals := data[9]
	encoded, err := solanaoutbound.SPLTransferCheckedData(amount, decimals)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: %v", ErrExecutionConflict, err)
	}
	if !bytes.Equal(encoded, data) {
		return 0, 0, fmt.Errorf(
			"%w: an SPL sweep leg's instruction data is not a TransferChecked",
			ErrExecutionConflict,
		)
	}
	return amount, decimals, nil
}

// Uint64() on a wider value truncates, which would sweep a small number and leave the rest.
func solanaLamportAmount(amount *big.Int) (uint64, error) {
	if amount == nil || amount.Sign() <= 0 {
		return 0, fmt.Errorf(
			"%w: Solana sweep amount is not positive", ErrExecutionConflict,
		)
	}
	if !amount.IsUint64() {
		return 0, fmt.Errorf(
			"%w: Solana sweep amount %s does not fit a u64",
			ErrExecutionConflict, amount,
		)
	}
	return amount.Uint64(), nil
}

func solanaLegMaximumFeeLamports(evidence executionPlanEvidence) int64 {
	if evidence.erc20Leg != nil {
		return evidence.erc20Leg.MaximumFeeAtomic.Coefficient().Int64()
	}
	if evidence.nativePlan != nil {
		return evidence.nativePlan.MaximumFeeAtomic.Coefficient().Int64()
	}
	return 0
}

// The sidecar supplies the blockhash horizon, which is not in the signed bytes.
func loadPersistedSolanaSweepAttempt(
	tx *gorm.DB,
	lease PreparationLease,
	ids deterministicExecutionIDs,
	expectedSourceAddress string,
) (PreparedSweepAttempt, bool, error) {
	var row struct {
		IntentID                uuid.UUID `gorm:"column:intent_id"`
		AllocationID            uuid.UUID `gorm:"column:allocation_id"`
		AllocationFencingToken  int64     `gorm:"column:allocation_fencing_token"`
		NonceStateID            uuid.UUID `gorm:"column:nonce_state_id"`
		Nonce                   *string   `gorm:"column:nonce"`
		ExecutionFencingToken   int64     `gorm:"column:execution_fencing_token"`
		TxHash                  string    `gorm:"column:tx_hash"`
		SignedTransactionBytes  []byte    `gorm:"column:signed_transaction_bytes"`
		SignedTransactionSHA256 []byte    `gorm:"column:signed_transaction_sha256"`
		SignerKeyReference      string    `gorm:"column:signer_key_reference"`
		SignerKeyVersion        string    `gorm:"column:signer_key_version"`
		Serializer              string    `gorm:"column:serializer"`
		Protocol                string    `gorm:"column:protocol"`
		ProtocolIdentity        string    `gorm:"column:protocol_identity"`
		SignedAt                time.Time `gorm:"column:signed_at"`
		RecentBlockhash         string    `gorm:"column:recent_blockhash"`
		LastValidBlockHeight    int64     `gorm:"column:last_valid_block_height"`
		FeePayer                string    `gorm:"column:fee_payer_address"`
		AttemptID               uuid.UUID `gorm:"column:attempt_id"`
		AttemptToken            uuid.UUID `gorm:"column:attempt_token"`
		AttemptNumber           int       `gorm:"column:attempt_number"`
		Provider                string    `gorm:"column:provider"`
		StartedAt               time.Time `gorm:"column:started_at"`
	}
	result := tx.Raw(`
		SELECT intent.id AS intent_id,
		       allocation.id AS allocation_id,
		       allocation.allocation_fencing_token,
		       allocation.nonce_state_id,
		       allocation.nonce::text AS nonce,
		       intent.execution_fencing_token, intent.tx_hash,
		       intent.signed_transaction_bytes, intent.signed_transaction_sha256,
		       intent.signer_key_reference, intent.signer_key_version,
		       intent.serializer, intent.protocol,
		       intent.protocol_identity::text AS protocol_identity,
		       intent.signed_at,
		       sidecar.recent_blockhash, sidecar.last_valid_block_height,
		       sidecar.fee_payer_address,
		       attempt.id AS attempt_id, attempt.attempt_token,
		       attempt.attempt_number, attempt.provider, attempt.started_at
		  FROM evm_sweep_signed_transaction_intents AS intent
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_sweep_nonce_allocation_id
		   AND allocation.evm_sweep_leg_execution_id = intent.evm_sweep_leg_execution_id
		   AND allocation.blockchain_id = intent.blockchain_id
		  JOIN solana_sweep_transaction_intents AS sidecar
		    ON sidecar.signed_transaction_intent_id = intent.id
		   AND sidecar.evm_sweep_leg_execution_id = intent.evm_sweep_leg_execution_id
		   AND sidecar.blockchain_id = intent.blockchain_id
		  JOIN evm_sweep_broadcast_attempts AS attempt
		    ON attempt.signed_transaction_intent_id = intent.id
		   AND attempt.evm_sweep_leg_execution_id = intent.evm_sweep_leg_execution_id
		   AND attempt.blockchain_id = intent.blockchain_id
		   AND attempt.reconciliation_case_id IS NULL
		 WHERE intent.evm_sweep_leg_execution_id = ?
		   AND intent.evm_sweep_item_id = ?
		   AND intent.blockchain_id = ?
		   AND intent.signing_generation = 1
	`, lease.ExecutionID, lease.ItemID, lease.BlockchainID).Scan(&row)
	if result.Error != nil {
		return PreparedSweepAttempt{}, false,
			fmt.Errorf("load persisted Solana sweep attempt: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return PreparedSweepAttempt{}, false, nil
	}
	if row.IntentID != ids.SignedIntentID ||
		row.AllocationID != ids.NonceAllocationID ||
		row.AttemptID != ids.BroadcastAttemptID ||
		row.AttemptToken != ids.BroadcastAttemptToken ||
		row.AttemptNumber != 1 ||
		row.ExecutionFencingToken != lease.FencingToken ||
		row.AllocationFencingToken <= 0 ||
		row.Serializer != solanaSweepSerializer ||
		row.Protocol != SolanaProfile.Namespace {
		return PreparedSweepAttempt{}, false, ErrExecutionConflict
	}
	if row.Nonce != nil && *row.Nonce != "" {
		return PreparedSweepAttempt{}, false, ErrExecutionConflict
	}
	if len(row.SignedTransactionSHA256) != sha256.Size {
		return PreparedSweepAttempt{}, false, ErrExecutionConflict
	}
	if row.NonceStateID == uuid.Nil || len(row.SignedTransactionBytes) == 0 {
		return PreparedSweepAttempt{}, false, ErrExecutionConflict
	}

	var identity map[string]any
	if err := json.Unmarshal([]byte(row.ProtocolIdentity), &identity); err != nil {
		return PreparedSweepAttempt{}, false, ErrExecutionConflict
	}
	var digest [sha256.Size]byte
	copy(digest[:], row.SignedTransactionSHA256)
	if err := verifyPersistedSolanaSweep(
		row.SignedTransactionBytes, row.TxHash, digest, identity,
		expectedSourceAddress, row.FeePayer, row.RecentBlockhash,
		uint64(row.LastValidBlockHeight),
	); err != nil {
		return PreparedSweepAttempt{}, false, err
	}

	return PreparedSweepAttempt{
		ExecutionID:             lease.ExecutionID,
		ExecutionFencingToken:   row.ExecutionFencingToken,
		NonceStateID:            row.NonceStateID,
		NonceAllocationID:       row.AllocationID,
		AllocationFencingToken:  row.AllocationFencingToken,
		signedTransactionBytes:  row.SignedTransactionBytes,
		SignedIntentID:          row.IntentID,
		BroadcastAttemptID:      row.AttemptID,
		BroadcastAttemptToken:   row.AttemptToken,
		AttemptNumber:           row.AttemptNumber,
		ProviderID:              row.Provider,
		TxHash:                  row.TxHash,
		SignedTransactionSHA256: digest,
		SignerKeyReference:      row.SignerKeyReference,
		SignerKeyVersion:        row.SignerKeyVersion,
		SignedAt:                row.SignedAt,
		BroadcastStartedAt:      row.StartedAt,
	}, true, nil
}
