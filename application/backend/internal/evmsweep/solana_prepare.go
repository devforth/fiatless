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
// evidence.
//
// It is the Solana twin of PrepareSignedAttempt and PrepareTronSignedAttempt,
// and it shares their locking wholesale through lockPreparationAuthority — so
// all three take session, item and execution in the same order as
// ClaimPreparation and cannot deadlock against each other.
//
// What is genuinely different:
//
//   - TWO KEYS. A Solana transaction names its fee payer separately from the
//     accounts it acts on, so the treasury signs as fee payer and the deposit
//     wallet signs as authority, in ONE atomic transaction. Both are resolved
//     BEFORE the fenced transaction opens, for the same reason the node call is:
//     a key round trip while holding the nonce cursor and the advisory
//     address-lane lock lets concurrent workers exhaust the pool and self-deadlock.
//   - THE RECENT BLOCKHASH replaces the account nonce as the replay fence, and
//     its last valid block height is what later makes a non-inclusion PROVABLE.
//   - THE TIMESTAMPS come from the DATABASE clock inside the transaction, because
//     the intent and its sidecar both carry a CHECK tying them to created_at.
//
// Both SOL and SPL legs are signed here. The leg's shape is decided by
// solanaSweepPlan, which dispatches on which plan the locked evidence carries.
// There is no ordering between legs to worry about, because a Solana
// consolidation is always exactly one leg.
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

	// Two cheap preflight reads, neither authoritative: they keep key material
	// out of a request that cannot sign, and keep a node call out of a retry that
	// must replay. The transaction below re-proves both under locks.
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
		// The two identities must be two different wallets. custody.identity
		// already refuses a treasury that IS the deposit wallet's row, and this
		// restates it on the addresses, because a consolidation whose source and
		// destination are one account would spend a fee to move nothing.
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
		// The TREASURY identity, re-derived under the locks and compared whole.
		// lockPreparationAuthority only compares the leg's own role, so without
		// this a treasury wallet re-pointed between the resolve and the signature
		// would pay for a transaction attributed to a wallet it no longer is.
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
				// The ceiling this leg was reserved against, denormalised onto the
				// sidecar so an operator can read what was held beside what was
				// signed without recomputing which plan a leg belonged to.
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
			// Both are REQUIRED by validInitialBroadcastAttempt. The Tron lane
			// shipped without them once and BroadcastInitial refused every freshly
			// signed sweep before making any node call.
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
// transaction, so its key can be resolved before the fenced transaction opens.
//
// It is advisory, exactly like loadCustodyIdentity: the transaction re-reads the
// same row under locks and compares the whole struct.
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

// validSolanaBlockhashWindow refuses a window that is already closed.
//
// Signing against one would produce a transaction the cluster can never accept,
// and persisting it would create immutable evidence of a send that cannot
// happen — which the expired-unsent exit would then correctly, and pointlessly,
// terminalise one poll later.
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

// solanaSweepPlan builds the consolidation from the locked plan.
//
// Every value comes from a row this transaction holds a lock on, never from the
// caller: the amount and the destination from the immutable plan, the source
// from the execution, the blockhash from the node reading validated above. That
// is what makes the signature a commitment to the plan rather than to whatever
// the worker believed.
func solanaSweepPlan(
	authority preparationAuthority,
	source ResolvedSolanaSourceSigner,
	treasury ResolvedSolanaSourceSigner,
	window solanaoutbound.BlockhashWindow,
) (solanaoutbound.SweepPlan, error) {
	// The signer must be the execution's source. The resolver already proved the
	// derived address matches the identity; this re-proves it against the row the
	// lock confirmed, because the builder takes its authority from the signer.
	if source.Address() != authority.Execution.SourceAddress {
		return solanaoutbound.SweepPlan{}, ErrCustodyIdentity
	}
	// And the treasury key must be the address the execution consolidates INTO.
	// On this chain the fee payer and the destination are the same account by
	// definition — the money is going home — so a mismatch here means the key
	// paying is not the key being paid.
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

// solanaSPLSweepPlan builds the token half.
//
// # The amount and the scale are READ BACK OFF THE PRICED BYTES
//
// Not re-derived from the plan's columns and not looked up from the asset table.
// evm_sweep_erc20_plan_legs.calldata holds the exact ten-byte instruction
// payload the fee was quoted for and a digest was pinned over, and decoding it
// is the only way to prove the signature commits to THOSE bytes. The decoded
// amount is then cross-checked against the plan's own token amount, so a leg
// whose bytes and columns disagree is refused rather than signed twice over.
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
	// A Solana consolidation has no funding leg, so a gas top-up reaching here is
	// a plan from another family wearing this one's clothes.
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

// decodeSolanaSPLTransferData reads the amount and the scale back out of a
// priced instruction payload, and refuses anything that does not re-encode to
// exactly the same bytes.
//
// The round-trip is the point. Reading the two fields alone would accept a
// payload whose discriminator named a DIFFERENT instruction — a burn, a
// close-account — while its amount bytes still parsed. Re-encoding proves the
// whole payload is the TransferChecked this lane priced.
func decodeSolanaSPLTransferData(data []byte) (uint64, uint8, error) {
	if len(data) != solanaoutbound.SPLTransferInstructionDataLength {
		return 0, 0, fmt.Errorf(
			"%w: an SPL sweep leg carries %d bytes of instruction data, want %d",
			ErrExecutionConflict, len(data),
			solanaoutbound.SPLTransferInstructionDataLength,
		)
	}
	// Layout: one discriminator byte, a little-endian u64 amount, one decimals
	// byte. The offsets are stated rather than computed so a change in the
	// instruction's shape fails the re-encode below instead of shifting silently.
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
// carries.
//
// The guard is not decoration. Coefficient().Uint64() on a wider value is
// undefined and in practice truncates, which would sweep a small number and
// leave the rest — and every address check would still pass. Refusing is the
// only safe answer, and it is also what U6's "full u64 range without the current
// signed int64 ceiling" means in this direction.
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
// bytes rather than trusting the row's summary of itself.
//
// It cannot reuse loadPersistedSweepAttempt or its Tron twin: the first parses
// the allocation's nonce unconditionally (NULL here) and decodes protocol
// identity into the typed evmoutbound shape, and the second joins the Tron
// sidecar, which a Solana intent has no row in.
//
// The sidecar is joined for the blockhash HORIZON. That number is not in the
// signed bytes — a Solana message carries the blockhash and nothing about when
// it stops being accepted — so the typed column is the only place it exists, and
// it is what the expired-unsent proof reads.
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
	// A replayed attempt must be as broadcastable as a fresh one. Both of these
	// were missing on the Tron path once, so a crash-and-retry produced an
	// attempt BroadcastInitial refused — the recovery path was as unbroadcastable
	// as the path it was recovering.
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
