package evmsweep

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/tronoutbound"
	"github.com/google/uuid"

	"gorm.io/gorm"
)

// tronSweepExpirationWindow is how long signed Tron bytes stay spendable. Too
// short and a congested node cannot include the transaction; too long and the
// expired_unsent exit, which releases a wedged fee hold, cannot fire. Thirty
// minutes is well above block cadence and inside the protocol's 24-hour ceiling.
const tronSweepExpirationWindow = 30 * time.Minute

// PrepareTronSignedAttempt signs one Tron sweep leg and commits the evidence.
// Locking is shared with PrepareSignedAttempt through lockPreparationAuthority,
// so both take session, item and execution in ClaimPreparation's order. The
// reference block replaces the nonce as the fork binding and is read before the
// fenced transaction opens (a node round trip under the nonce cursor and the
// lane lock lets workers exhaust the pool); timestamps come from the database
// clock; the signature commits to the reference block and an expiration. TRX
// and TRC-20 legs both come through tronSweepRequest, and the ordering between
// a TRC-20 plan's legs is validate_new_evm_sweep_leg_execution's concern.
func (s *ExecutionStore) PrepareTronSignedAttempt(
	ctx context.Context,
	lease PreparationLease,
	network TronPlanningNetwork,
) (*PreparedSweepAttempt, error) {
	if s == nil || s.db == nil || ctx == nil || !validPreparationLease(lease) {
		return nil, errors.New("invalid Tron sweep signed preparation")
	}
	if nilInterface(s.tronResolver) {
		return nil, errors.New("Tron sweep preparation requires a Tron signer resolver")
	}
	if lease.BlockchainID != network.blockchainID || nilInterface(network.node) {
		return nil, errors.New("Tron sweep preparation network does not match the lease")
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

	var preIdentity SourceSignerIdentity
	var resolved ResolvedTronSourceSigner
	var reference tronoutbound.ReferenceBlock
	if !signedAlready {
		preIdentity, err = s.loadCustodyIdentity(ctx, lease)
		if err != nil {
			return nil, normalizeExecutionError(err)
		}
		resolved, err = s.tronResolver.ResolveTronSourceSigner(ctx, preIdentity)
		if err != nil {
			return nil, normalizeExecutionError(err)
		}
		// The node call, outside the fenced transaction. Its answer is validated
		// inside, against the identity the locks confirm.
		reference, err = network.node.ReferenceBlockAtHead(ctx)
		if err != nil {
			return nil, normalizeExecutionError(err)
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
			tx, s.policies, lease, session, preIdentity, signedAlready,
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

		replayed, found, err := loadPersistedTronSweepAttempt(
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
			// without a signer resolved for this exact identity; retry instead.
			return ErrExecutionUnavailable
		}

		// Database clock: the sidecar CHECKs transaction_timestamp against
		// created_at.
		now, err := loadPlanningDatabaseTime(tx)
		if err != nil {
			return err
		}
		// The same proof BroadcastInitial re-runs before sending. Signing
		// without it commits a key to bytes the broadcast will refuse: a
		// dependent token leg needs an observation newer than its top-up.
		if err := validateFreshPreparationPlan(tx, session, authority, now); err != nil {
			return err
		}
		request, err := tronSweepRequest(authority, resolved, reference, now)
		if err != nil {
			return err
		}
		signed, err := tronoutbound.BuildSignedTransaction(
			resolved.signerFor(), request,
		)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrExecutionSigning, err)
		}
		evidence, err := persistTronSignedAttempt(
			tx, ids, lease, authority.Execution, TronSigningInput{
				Signed:       signed,
				KeyReference: resolved.SignerKeyReference(),
				KeyVersion:   resolved.SignerKeyVersion(),
				ProviderID:   network.provider,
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
			// The exact bytes BroadcastInitial sends verbatim.
			signedTransactionBytes: signed.WireBytes(),
			SignerKeyReference:     resolved.SignerKeyReference(),
			SignerKeyVersion:       resolved.SignerKeyVersion(),
			SignedAt:               evidence.SignedAt,
			BroadcastStartedAt:     evidence.SignedAt,
		}
		return nil
	})
	if err != nil {
		return nil, normalizeExecutionError(err)
	}
	return &attempt, nil
}

// tronSweepRequest builds the transaction from the locked plan. Every value
// comes from a row this transaction holds a lock on, never from the caller.
func tronSweepRequest(
	authority preparationAuthority,
	resolved ResolvedTronSourceSigner,
	reference tronoutbound.ReferenceBlock,
	now time.Time,
) (tronoutbound.Request, error) {
	// A TRC-20 plan has its own builder: its legs move different assets in
	// opposite directions, and the native arm would sign the token amount as TRX.
	if authority.Evidence.erc20Plan != nil {
		return tronTRC20SweepRequest(authority, resolved, reference, now)
	}
	if authority.Evidence.nativePlan == nil {
		return tronoutbound.Request{}, fmt.Errorf(
			"%w: Tron sweep signing has neither a native nor a TRC-20 plan",
			ErrExecutionConflict,
		)
	}
	plan := authority.Evidence.nativePlan
	if plan.Outcome != models.EVMSweepNativePlanOutcomeTransfer {
		return tronoutbound.Request{}, fmt.Errorf(
			"%w: a %s Tron plan has nothing to sign", ErrExecutionConflict, plan.Outcome,
		)
	}
	amount := plan.AmountAtomic.Coefficient()
	if amount == nil || amount.Sign() <= 0 {
		return tronoutbound.Request{}, fmt.Errorf(
			"%w: Tron sweep amount is not positive", ErrExecutionConflict,
		)
	}
	// The signer must be the execution's source, re-proved against the locked
	// row because the builder takes its `from` from the signer.
	if resolved.Address() != authority.Execution.SourceAddress {
		return tronoutbound.Request{}, ErrCustodyIdentity
	}
	if authority.Execution.DestinationAddress != plan.DestinationAddress {
		return tronoutbound.Request{}, ErrExecutionConflict
	}

	// A zero clock would put the epoch in transaction_timestamp, which the
	// sidecar's CHECK against created_at refuses after the signature exists.
	if now.IsZero() {
		return tronoutbound.Request{}, fmt.Errorf(
			"%w: Tron sweep signing requires a database timestamp", ErrExecutionSigning,
		)
	}
	return tronoutbound.Request{
		RefBlockNumber: reference.Number,
		RefBlockID:     append([]byte(nil), reference.ID...),
		Timestamp:      now,
		Expiration:     now.Add(tronSweepExpirationWindow),
		// Zero: a plain TRX transfer spends bandwidth, not energy.
		FeeLimitSun: 0,
		From:        authority.Execution.SourceAddress,
		To:          plan.DestinationAddress,
		Contract:    nil,
		AmountSun:   new(big.Int).Set(amount),
	}, nil
}

// tronTRC20SweepRequest builds the transaction for one leg of a TRC-20 plan:
//
//	gas_top_up      treasury -> source, native TRX, value = the leg's shortfall
//	token_transfer  source -> treasury, the token, value = the plan's amount
//
// Both are read from the leg, which is the row the fee was priced against and
// the ordering rule keys on; the plan carries no top-up value.
func tronTRC20SweepRequest(
	authority preparationAuthority,
	resolved ResolvedTronSourceSigner,
	reference tronoutbound.ReferenceBlock,
	now time.Time,
) (tronoutbound.Request, error) {
	plan, leg := authority.Evidence.erc20Plan, authority.Evidence.erc20Leg
	if plan == nil || leg == nil {
		return tronoutbound.Request{}, fmt.Errorf(
			"%w: a TRC-20 sweep leg has no plan or no leg evidence", ErrExecutionConflict,
		)
	}
	if plan.Outcome != models.EVMSweepERC20PlanOutcomeTransfer {
		return tronoutbound.Request{}, fmt.Errorf(
			"%w: a %s TRC-20 plan has nothing to sign", ErrExecutionConflict, plan.Outcome,
		)
	}
	if leg.ERC20PlanID != plan.ID || leg.BlockchainID != plan.BlockchainID {
		return tronoutbound.Request{}, ErrExecutionConflict
	}
	if leg.FeeMode != models.EVMSweepFeeModeTronResource {
		return tronoutbound.Request{}, fmt.Errorf(
			"%w: a TRC-20 sweep leg priced as %s cannot be signed for Tron",
			ErrExecutionConflict, leg.FeeMode,
		)
	}
	// The signer must be the execution's source (custody), and that must be the
	// leg's from-address, which stops a treasury key signing the token leg.
	if resolved.Address() != authority.Execution.SourceAddress {
		return tronoutbound.Request{}, ErrCustodyIdentity
	}
	if authority.Execution.SourceAddress != leg.FromAddress {
		return tronoutbound.Request{}, ErrExecutionConflict
	}
	// The destination is checked per kind below, not against leg.ToAddress: for
	// a token transfer the execution's destination is the treasury while the
	// leg's to-address is the token contract.
	if now.IsZero() {
		return tronoutbound.Request{}, fmt.Errorf(
			"%w: Tron sweep signing requires a database timestamp", ErrExecutionSigning,
		)
	}

	request := tronoutbound.Request{
		RefBlockNumber: reference.Number,
		RefBlockID:     append([]byte(nil), reference.ID...),
		Timestamp:      now,
		Expiration:     now.Add(tronSweepExpirationWindow),
	}
	switch leg.Kind {
	case models.EVMSweepERC20PlanLegKindGasTopUp:
		value := leg.ValueAtomic.Coefficient()
		if value == nil || value.Sign() <= 0 {
			return tronoutbound.Request{}, fmt.Errorf(
				"%w: a gas top-up leg carries no value", ErrExecutionConflict,
			)
		}
		if len(leg.Calldata) != 0 {
			return tronoutbound.Request{}, fmt.Errorf(
				"%w: a gas top-up leg carries calldata", ErrExecutionConflict,
			)
		}
		// A top-up moves TRX to the deposit address, so the two destinations agree.
		if authority.Execution.DestinationAddress != leg.ToAddress ||
			leg.ToAddress != plan.SourceAddress {
			return tronoutbound.Request{}, ErrExecutionConflict
		}
		// A plain TRX transfer spends bandwidth, not energy.
		request.FeeLimitSun = 0
		request.From = leg.FromAddress
		request.To = leg.ToAddress
		request.Contract = nil
		request.AmountSun = new(big.Int).Set(value)

	case models.EVMSweepERC20PlanLegKindTokenTransfer:
		if !leg.ValueAtomic.IsZero() {
			return tronoutbound.Request{}, fmt.Errorf(
				"%w: a TRC-20 token leg carries native value", ErrExecutionConflict,
			)
		}
		amount := plan.TokenAmountAtomic.Coefficient()
		if amount == nil || amount.Sign() <= 0 {
			return tronoutbound.Request{}, fmt.Errorf(
				"%w: a TRC-20 token leg has no amount", ErrExecutionConflict,
			)
		}
		// `To` is the token recipient, not the leg's to-address (the contract).
		// Passing the contract as recipient sends the tokens to the contract
		// itself, which succeeds on chain and is unrecoverable.
		if leg.ToAddress != plan.TokenContractAddress {
			return tronoutbound.Request{}, ErrExecutionConflict
		}
		// The execution's destination is the treasury, where the tokens go.
		if authority.Execution.DestinationAddress != plan.TreasuryAddress {
			return tronoutbound.Request{}, ErrExecutionConflict
		}
		contract := plan.TokenContractAddress
		// positiveAtomicAmount honours the exponent and the int64 bound; a
		// too-small fee limit runs out of energy on chain after the top-up TRX
		// is already spent.
		feeCeiling, ok := positiveAtomicAmount(leg.MaximumFeeAtomic)
		if !ok || !feeCeiling.IsInt64() {
			return tronoutbound.Request{}, fmt.Errorf(
				"%w: the TRC-20 leg's fee ceiling is not a usable SUN amount",
				ErrExecutionConflict,
			)
		}
		request.FeeLimitSun = feeCeiling.Int64()
		request.From = leg.FromAddress
		request.To = plan.TreasuryAddress
		request.Contract = &contract
		request.AmountSun = new(big.Int).Set(amount)

		// The builder re-encodes the calldata from To and AmountSun; it must
		// reproduce the bytes the plan priced and pinned a digest for.
		encoded, err := tronTRC20TransferCalldataFor(plan.TreasuryAddress, amount)
		if err != nil {
			return tronoutbound.Request{}, err
		}
		if !bytes.Equal(encoded, leg.Calldata) {
			return tronoutbound.Request{}, fmt.Errorf(
				"%w: the TRC-20 leg's calldata does not match its plan",
				ErrExecutionConflict,
			)
		}

	default:
		return tronoutbound.Request{}, fmt.Errorf(
			"%w: unsupported TRC-20 sweep leg kind %q", ErrExecutionConflict, leg.Kind,
		)
	}
	return request, nil
}

// loadPersistedTronSweepAttempt replays committed evidence, re-verifying the
// bytes rather than trusting the row. It cannot reuse loadPersistedSweepAttempt,
// which parses a nonce that is NULL here and decodes an EVM identity. The
// sidecar is joined for the reference block number, of which the signed bytes
// carry only the low two bytes.
func loadPersistedTronSweepAttempt(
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
		RefBlockNumber          int64     `gorm:"column:ref_block_number"`
		SidecarExpiration       time.Time `gorm:"column:expiration"`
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
		       sidecar.ref_block_number, sidecar.expiration,
		       attempt.id AS attempt_id, attempt.attempt_token,
		       attempt.attempt_number, attempt.provider, attempt.started_at
		  FROM evm_sweep_signed_transaction_intents AS intent
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_sweep_nonce_allocation_id
		   AND allocation.evm_sweep_leg_execution_id = intent.evm_sweep_leg_execution_id
		   AND allocation.blockchain_id = intent.blockchain_id
		  JOIN tron_sweep_transaction_intents AS sidecar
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
			fmt.Errorf("load persisted Tron sweep attempt: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return PreparedSweepAttempt{}, false, nil
	}
	// Every identifier must be the deterministic one, so a replay can never return
	// another lease's evidence.
	if row.IntentID != ids.SignedIntentID ||
		row.AllocationID != ids.NonceAllocationID ||
		row.AttemptID != ids.BroadcastAttemptID ||
		row.AttemptToken != ids.BroadcastAttemptToken ||
		row.AttemptNumber != 1 ||
		row.ExecutionFencingToken != lease.FencingToken ||
		row.AllocationFencingToken <= 0 ||
		row.Serializer != tronSweepSerializer ||
		row.Protocol != TronProfile.Namespace {
		return PreparedSweepAttempt{}, false, ErrExecutionConflict
	}
	// A Tron allocation must carry no nonce. One appearing here means the lane
	// burned a replay slot this signature knows nothing about.
	if row.Nonce != nil && *row.Nonce != "" {
		return PreparedSweepAttempt{}, false, ErrExecutionConflict
	}
	if len(row.SignedTransactionSHA256) != sha256.Size {
		return PreparedSweepAttempt{}, false, ErrExecutionConflict
	}

	var identity map[string]any
	if err := json.Unmarshal([]byte(row.ProtocolIdentity), &identity); err != nil {
		return PreparedSweepAttempt{}, false, ErrExecutionConflict
	}
	var digest [sha256.Size]byte
	copy(digest[:], row.SignedTransactionSHA256)
	verified, err := tronoutbound.VerifyPersistedSignedTransaction(
		tronoutbound.PersistedSignedTransactionEvidence{
			WireBytes:        row.SignedTransactionBytes,
			TxHash:           row.TxHash,
			SHA256:           digest,
			ProtocolIdentity: identity,
		},
		expectedSourceAddress,
		row.RefBlockNumber,
	)
	if err != nil {
		return PreparedSweepAttempt{}, false, fmt.Errorf(
			"%w: persisted Tron sweep bytes did not verify", ErrExecutionConflict,
		)
	}
	// The sidecar's expiration must be the one inside the verified bytes: the
	// expired_unsent proof reads the sidecar's.
	if !verified.Parameters().Expiration.Equal(row.SidecarExpiration) {
		return PreparedSweepAttempt{}, false, fmt.Errorf(
			"%w: the Tron sidecar expiration disagrees with the signed bytes",
			ErrExecutionConflict,
		)
	}

	// A replayed attempt must be as broadcastable as a fresh one.
	if row.NonceStateID == uuid.Nil || len(row.SignedTransactionBytes) == 0 {
		return PreparedSweepAttempt{}, false, ErrExecutionConflict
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
