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

// tronSweepExpirationWindow is how long signed Tron bytes stay spendable.
//
// It is a deployment constant rather than a knob because it is load bearing in
// two opposite directions. Too short and a transaction expires before a congested
// node includes it, wasting the plan. Too long and the expired_unsent exit --
// which is what releases a wedged fee hold -- cannot fire for that long, so the
// project's balance stays understated. Thirty minutes is comfortably above Tron's
// block cadence and well inside its own 24-hour protocol ceiling.
const tronSweepExpirationWindow = 30 * time.Minute

// PrepareTronSignedAttempt signs one Tron sweep leg and commits the evidence.
//
// It is the Tron twin of PrepareSignedAttempt and shares that path's locking
// wholesale through lockPreparationAuthority, so both take session, item and
// execution in the same order as ClaimPreparation and cannot deadlock against
// each other.
//
// What is genuinely different is only the transaction being signed:
//
//   - the reference block replaces the account nonce as the fork binding, and it
//     is read from the node BEFORE the fenced transaction opens, for the same
//     reason signer resolution is: a node round trip while holding the nonce
//     cursor and the advisory address-lane lock lets concurrent workers exhaust
//     the pool and self-deadlock;
//   - the timestamps come from the DATABASE clock inside the transaction, because
//     both the intent and its sidecar carry a CHECK tying them to created_at;
//   - there is no nonce to sign against, so the signature commits to the
//     reference block and an expiration instead.
//
// Both native TRX and TRC-20 legs are signed here. The leg's shape is decided by
// tronSweepRequest, which dispatches on which plan the locked evidence carries;
// the ordering between a TRC-20 plan's two legs is not this function's concern,
// because migration 33 refuses to insert the token leg's execution at all until
// the gas top-up's has settled.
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

		// The clock, read from the database inside this transaction. Signing with
		// the worker's own clock would put a transaction_timestamp in the sidecar
		// that its CHECK against created_at can refuse whenever the hosts drift.
		now, err := loadPlanningDatabaseTime(tx)
		if err != nil {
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
			// Both of these are REQUIRED by validInitialBroadcastAttempt. They
			// were computed by the signer and then dropped, so BroadcastInitial
			// refused every freshly signed Tron sweep.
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
			// The EXACT bytes. validInitialBroadcastAttempt requires a non-empty
			// body, and BroadcastInitial sends this value verbatim -- an attempt
			// without it is refused before any node call.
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

// tronSweepRequest builds the transaction from the locked plan.
//
// Every value comes from a row this transaction holds a lock on, not from the
// caller: the amount and destination from the immutable plan, the source from the
// execution, and the timestamps from the database clock. That is what makes the
// signature a commitment to the plan rather than to whatever the worker believed.
func tronSweepRequest(
	authority preparationAuthority,
	resolved ResolvedTronSourceSigner,
	reference tronoutbound.ReferenceBlock,
	now time.Time,
) (tronoutbound.Request, error) {
	// A TRC-20 plan is signed by its own builder: its two legs move different
	// assets in opposite directions, and neither is a bare TRX transfer of the
	// plan's amount. Falling through to the native arm would sign the token
	// amount as TRX.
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
	// The signer must be the execution's source. The resolver already proved the
	// derived address matches the identity; this re-proves it against the row the
	// lock confirmed, because the builder takes its `from` from the signer.
	if resolved.Address() != authority.Execution.SourceAddress {
		return tronoutbound.Request{}, ErrCustodyIdentity
	}
	if authority.Execution.DestinationAddress != plan.DestinationAddress {
		return tronoutbound.Request{}, ErrExecutionConflict
	}

	// The caller supplies the database clock. A zero value would produce a
	// transaction_timestamp of the epoch, which the sidecar's
	// `transaction_timestamp >= created_at - 10 minutes` CHECK refuses -- after the
	// signature exists, so the whole transaction rolls back.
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
		// Zero: a plain TRX transfer spends bandwidth, not energy, and a non-zero
		// fee limit on one is what migration 34's tron_resource arm refuses.
		FeeLimitSun: 0,
		From:        authority.Execution.SourceAddress,
		To:          plan.DestinationAddress,
		Contract:    nil,
		AmountSun:   new(big.Int).Set(amount),
	}, nil
}

// tronTRC20SweepRequest builds the transaction for one leg of a TRC-20 plan.
//
// The two legs move different assets in opposite directions, and getting either
// backwards is unrecoverable:
//
//	gas_top_up      treasury -> source, NATIVE TRX, value = the leg's shortfall
//	token_transfer  source -> treasury, the TOKEN, value = the plan's amount
//
// Both are read from the LEG, not from the plan, with one exception noted below.
// The leg is the row the fee was priced against and the row the schema's
// ordering rule keys on; the plan carries the token amount but not the top-up's
// value, so a builder that read only the plan would have to invent one.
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
	// The signer must be the execution's source, and the execution's source must
	// be the leg's from-address. The first is a custody check, the second is what
	// stops a treasury key signing the token leg or vice versa -- and the schema
	// pins the pairing too, but only at INSERT, long after the signature exists.
	if resolved.Address() != authority.Execution.SourceAddress {
		return tronoutbound.Request{}, ErrCustodyIdentity
	}
	if authority.Execution.SourceAddress != leg.FromAddress {
		return tronoutbound.Request{}, ErrExecutionConflict
	}
	// The DESTINATION is checked per kind, below, and deliberately not against
	// leg.ToAddress here.
	//
	// For a token transfer those two are different things by design: the
	// execution's destination is the TREASURY (migration 39's trigger requires
	// exactly that), while the leg's to-address is the token CONTRACT, because
	// that is what the transaction is addressed to. Comparing them made the
	// guard unsatisfiable, so no TRC-20 token leg could ever be signed -- and it
	// failed as a generic execution conflict, naming neither address.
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
		// A top-up moves native TRX to the deposit address, so the execution's
		// destination and the leg's to-address ARE the same value here.
		if authority.Execution.DestinationAddress != leg.ToAddress ||
			leg.ToAddress != plan.SourceAddress {
			return tronoutbound.Request{}, ErrExecutionConflict
		}
		// A plain TRX transfer spends bandwidth, not energy, so the fee limit is
		// zero -- the same rule the native path follows and migration 34's
		// tron_resource arm enforces.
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
		// `To` here is the token RECIPIENT, not the leg's to-address. The leg's
		// to-address is the CONTRACT, because that is what the transaction is
		// addressed to; the recipient lives in the calldata. Passing the contract
		// as the recipient would transfer the tokens to the token contract
		// itself, which succeeds on chain and is unrecoverable.
		if leg.ToAddress != plan.TokenContractAddress {
			return tronoutbound.Request{}, ErrExecutionConflict
		}
		// And the EXECUTION's destination is the treasury, which is what the
		// tokens actually go to and what migration 39 pins.
		if authority.Execution.DestinationAddress != plan.TreasuryAddress {
			return tronoutbound.Request{}, ErrExecutionConflict
		}
		contract := plan.TokenContractAddress
		// Coefficient().Int64() alone was the only atomic amount in this package
		// read without a guard, and it drops the exponent: a ceiling stored as
		// 15000000.00 (coefficient 1500000000, exponent -2) would become a
		// 1500 TRX energy cap against a 15 TRX hold. Int64() on a value beyond
		// int64 is undefined and in practice wraps, which can yield a tiny or
		// negative cap -- and a too-small fee limit makes the transfer run out of
		// energy on chain, burning the fee and sweeping nothing after the top-up
		// TRX is already spent.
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

		// The builder re-encodes the calldata from To and AmountSun. It must
		// reproduce the exact bytes the plan priced and pinned a digest for --
		// otherwise the fee was quoted for one call and the signature commits to
		// another. Both sides call the same encoder, so this is a cheap assertion
		// that they were given the same inputs.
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
// bytes rather than trusting the row's summary of itself.
//
// It cannot reuse loadPersistedSweepAttempt for two reasons, both of which would
// surface as a spurious error rather than a wrong answer: that loader parses the
// allocation's nonce unconditionally (NULL on Tron), and it decodes
// protocol_identity into the typed evmoutbound.ProtocolIdentity, which a Tron
// document does not fit.
//
// The sidecar is joined for the reference block NUMBER. That value is not in the
// signed bytes -- Tron's body carries only the low two bytes of the height -- so
// the typed column is the only place it exists, and handing it to the verifier is
// what lets the verifier cross-check the two bytes that ARE carried.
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
	// The sidecar's expiration must be the one inside the verified bytes. They are
	// two copies of the same fact, and the expired_unsent proof reads the sidecar's
	// -- so a disagreement would let the exit fire against a window the signed
	// bytes do not have.
	if !verified.Parameters().Expiration.Equal(row.SidecarExpiration) {
		return PreparedSweepAttempt{}, false, fmt.Errorf(
			"%w: the Tron sidecar expiration disagrees with the signed bytes",
			ErrExecutionConflict,
		)
	}

	// A replayed attempt must be as broadcastable as a fresh one. The nonce
	// state id and the wire bytes were both missing here, so a crash-and-retry
	// produced an attempt BroadcastInitial refused -- the recovery path was as
	// unbroadcastable as the path it was recovering.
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
