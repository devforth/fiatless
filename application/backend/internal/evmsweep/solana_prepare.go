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

// PrepareSolanaSignedAttempt signs one Solana consolidation and commits the
// evidence. Locking is shared with the EVM and Tron twins through
// lockPreparationAuthority, so all three take session, item and execution in
// ClaimPreparation's order. Two keys sign one atomic transaction (treasury as
// fee payer, deposit wallet as authority), both resolved before the fenced
// transaction opens; the recent blockhash replaces the nonce as the replay
// fence; timestamps come from the database clock. A consolidation is always
// exactly one leg, SOL or SPL, chosen by solanaSweepPlan.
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

	// Two preflight reads, neither authoritative: they keep key material out of
	// a request that cannot sign and a node call out of a retry that must
	// replay. The transaction re-proves both under locks.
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
		// custody.identity already refuses a treasury row equal to the deposit
		// wallet's; this restates it on the addresses.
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
		// The node call, outside the fenced transaction. Its answer is validated
		// inside, against the identity the locks confirm.
		window, err = network.node.BlockhashWindow(ctx)
		if err != nil {
			return nil, normalizeExecutionError(err)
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
			tx, s.policies, lease, session, sourceIdentity, signedAlready,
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
			// The preflight saw evidence that is not here under locks. Never sign
			// without keys resolved for these exact identities; retry instead.
			return ErrExecutionUnavailable
		}
		now, err := loadPlanningDatabaseTime(tx)
		if err != nil {
			return err
		}
		if err := validateFreshPreparationPlan(tx, session, authority, now); err != nil {
			return err
		}
		// The treasury identity, re-derived under the locks and compared whole:
		// lockPreparationAuthority only compares the leg's own role.
		lockedTreasury, err := authority.Custody.identity(
			session.ProjectID, session.BlockchainID, SignerRoleTreasury,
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
				Signed: signed,
				// The ceiling this leg was reserved against, for the sidecar.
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
			ExecutionID:           lease.ExecutionID,
			ExecutionFencingToken: lease.FencingToken,
			// Both are required by validInitialBroadcastAttempt.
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

// loadSolanaTreasuryIdentity reads the treasury's custody identity outside any
// transaction, advisory like loadCustodyIdentity: the transaction re-reads it
// under locks and compares the whole struct.
func (s *ExecutionStore) loadSolanaTreasuryIdentity(
	ctx context.Context,
	lease PreparationLease,
) (SourceSignerIdentity, error) {
	custody, err := readExecutionCustody(
		s.db.WithContext(ctx), lease.ItemID, lease.SessionID,
		lease.ProjectID, lease.BlockchainID, lease.ChainAssetID, false,
	)
	if err != nil {
		return SourceSignerIdentity{}, err
	}
	return custody.identity(lease.ProjectID, lease.BlockchainID, SignerRoleTreasury)
}

// validSolanaBlockhashWindow refuses a window that is already closed: signing
// against one persists evidence of a send that can never happen.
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

// solanaSweepPlan builds the consolidation from the locked plan. Every value
// comes from a row this transaction holds a lock on, never from the caller.
func solanaSweepPlan(
	authority preparationAuthority,
	source ResolvedSolanaSourceSigner,
	treasury ResolvedSolanaSourceSigner,
	window solanaoutbound.BlockhashWindow,
) (solanaoutbound.SweepPlan, error) {
	// The signer must be the execution's source, re-proved against the locked
	// row because the builder takes its authority from the signer.
	if source.Address() != authority.Execution.SourceAddress {
		return solanaoutbound.SweepPlan{}, ErrCustodyIdentity
	}
	// The fee payer and the destination are the same account: the money is
	// going home, so a mismatch means the key paying is not the key being paid.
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

// solanaSPLSweepPlan builds the token half. The amount and the scale are read
// back off the priced calldata, not the plan's columns: decoding the bytes the
// digest was pinned over is the only proof the signature commits to them, and
// the decoded amount is cross-checked against the plan's token amount.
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
	// A Solana consolidation has no funding leg.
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

// decodeSolanaSPLTransferData reads the amount and scale out of a priced
// instruction payload and refuses anything that does not re-encode to the same
// bytes: reading the fields alone would accept a burn or close-account whose
// amount bytes still parsed.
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

// solanaLamportAmount narrows a stored atomic amount to the u64 an instruction
// carries. Uint64() on a wider value truncates, which would sweep a small
// number and leave the rest while every address check still passed.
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

// solanaLegMaximumFeeLamports is the ceiling this leg was reserved against.
func solanaLegMaximumFeeLamports(evidence executionPlanEvidence) int64 {
	if evidence.erc20Leg != nil {
		return evidence.erc20Leg.MaximumFeeAtomic.Coefficient().Int64()
	}
	if evidence.nativePlan != nil {
		return evidence.nativePlan.MaximumFeeAtomic.Coefficient().Int64()
	}
	return 0
}

// loadPersistedSolanaSweepAttempt replays committed evidence, re-verifying the
// bytes rather than trusting the row. It cannot reuse loadPersistedSweepAttempt
// (parses a nonce that is NULL here, decodes an EVM identity) or the Tron twin
// (joins the Tron sidecar). The sidecar is joined for the blockhash horizon,
// which is not in the signed bytes.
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
	// Every identifier must be the deterministic one, so a replay can never
	// return another lease's evidence.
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
	// A Solana allocation must carry no nonce. One appearing here means the lane
	// burned a replay slot this signature knows nothing about.
	if row.Nonce != nil && *row.Nonce != "" {
		return PreparedSweepAttempt{}, false, ErrExecutionConflict
	}
	if len(row.SignedTransactionSHA256) != sha256.Size {
		return PreparedSweepAttempt{}, false, ErrExecutionConflict
	}
	// A replayed attempt must be as broadcastable as a fresh one.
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
