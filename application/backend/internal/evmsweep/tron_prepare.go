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
	"fiatless/internal/sweeps"
	"fiatless/internal/tronoutbound"

	"github.com/google/uuid"

	"gorm.io/gorm"
)

// Shorter risks non-inclusion; longer delays the expiry proof that frees a hold (protocol max 24 h).
// A var only so a test can outlive it.
var tronSweepExpirationWindow = 30 * time.Minute

// Locks session, item, execution in ClaimPreparation's order; the node is read before the transaction.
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

	var preIdentity SourceSignerIdentity
	var resolved ResolvedTronSourceSigner
	var reference tronoutbound.ReferenceBlock
	var prices TronFeePrices
	var tokenCall tronTokenLegCall
	if !signedAlready {
		preIdentity, err = s.loadCustodyIdentity(ctx, lease)
		if err != nil {
			return nil, normalizeExecutionError(err)
		}
		resolved, err = s.tronResolver.ResolveTronSourceSigner(ctx, preIdentity)
		if err != nil {
			return nil, normalizeExecutionError(err)
		}
		// The token leg's fee limit is its ceiling less the bandwidth burned outside it, at today's price.
		if lease.Kind == string(models.EVMSweepERC20PlanLegKindTokenTransfer) {
			prices, err = network.node.FeePricesAtHead(ctx)
			if err != nil {
				return nil, normalizeExecutionError(err)
			}
			tokenCall, err = s.quoteTronTokenLeg(ctx, lease, network, prices)
			if err != nil {
				return nil, normalizeExecutionError(err)
			}
		}
		head, err := network.node.ReferenceBlockAtHead(ctx)
		if err != nil {
			return nil, normalizeExecutionError(err)
		}
		// The scanner's newest block, never the node's head: back-pressure until it holds one.
		reference, err = tronoutbound.ScannedReference(ctx, s.db, lease.BlockchainID, head.Number)
		if err != nil {
			return nil, normalizeExecutionError(fmt.Errorf("%w: %w", ErrCheckpointUnavailable, err))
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
			tx, s.policies.Current(), lease, session, preIdentity, signedAlready,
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
			// Evidence vanished under locks: never sign without a key resolved for this identity; retry.
			return ErrExecutionUnavailable
		}

		// Database clock: the sidecar CHECKs transaction_timestamp against created_at.
		now, err := loadPlanningDatabaseTime(tx)
		if err != nil {
			return err
		}
		// BroadcastInitial re-runs this proof; skipping it signs bytes the broadcast will refuse.
		if err := validateFreshPreparationPlan(tx, session, authority, now); err != nil {
			return err
		}
		if err := tokenCall.stillPriced(authority.Evidence.erc20Leg); err != nil {
			return err
		}
		request, err := tronSweepRequest(authority, resolved, reference, prices.BandwidthPerByte, now)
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
			SignerKeyReference:      resolved.SignerKeyReference(),
			SignerKeyVersion:        resolved.SignerKeyVersion(),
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

// Every value comes from a locked row, never from the caller; the node gives only the reference block and a price.
func tronSweepRequest(
	authority preparationAuthority,
	resolved ResolvedTronSourceSigner,
	reference tronoutbound.ReferenceBlock,
	bandwidthSunPerByte int64,
	now time.Time,
) (tronoutbound.Request, error) {
	// Never the native arm for a TRC-20 plan: it would sign the token amount as TRX.
	if authority.Evidence.erc20Plan != nil {
		return tronTRC20SweepRequest(authority, resolved, reference, bandwidthSunPerByte, now)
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
	// Re-proved against the locked row: the builder takes `from` from the signer.
	if resolved.Address() != authority.Execution.SourceAddress {
		return tronoutbound.Request{}, ErrCustodyIdentity
	}
	if authority.Execution.DestinationAddress != plan.DestinationAddress {
		return tronoutbound.Request{}, ErrExecutionConflict
	}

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

// gas_top_up: treasury -> source in TRX; token_transfer: source -> treasury in the token.
func tronTRC20SweepRequest(
	authority preparationAuthority,
	resolved ResolvedTronSourceSigner,
	reference tronoutbound.ReferenceBlock,
	bandwidthSunPerByte int64,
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
	// Source must be the leg's from-address, which stops a treasury key signing the token leg.
	if resolved.Address() != authority.Execution.SourceAddress {
		return tronoutbound.Request{}, ErrCustodyIdentity
	}
	if authority.Execution.SourceAddress != leg.FromAddress {
		return tronoutbound.Request{}, ErrExecutionConflict
	}
	// Destination is checked per kind: for a token leg, ToAddress is the contract, not the treasury.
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
		// `To` is the recipient, not the contract: tokens sent to the contract are unrecoverable.
		if leg.ToAddress != plan.TokenContractAddress {
			return tronoutbound.Request{}, ErrExecutionConflict
		}
		if authority.Execution.DestinationAddress != plan.TreasuryAddress {
			return tronoutbound.Request{}, ErrExecutionConflict
		}
		contract := plan.TokenContractAddress
		feeCeiling, ok := positiveAtomicAmount(leg.MaximumFeeAtomic)
		if !ok || !feeCeiling.IsInt64() {
			return tronoutbound.Request{}, fmt.Errorf(
				"%w: the TRC-20 leg's fee ceiling is not a usable SUN amount",
				ErrExecutionConflict,
			)
		}
		// fee_limit caps only energy; the bandwidth is burned on top, so it takes the ceiling's energy share.
		bandwidth, err := sweeps.TronMultiply(sweeps.TronTRC20TransferBytes, bandwidthSunPerByte)
		if err != nil || bandwidthSunPerByte <= 0 || bandwidth >= feeCeiling.Int64() {
			return tronoutbound.Request{}, fmt.Errorf(
				"%w: the TRC-20 leg's fee ceiling leaves no energy beside its bandwidth",
				ErrExecutionConflict,
			)
		}
		request.FeeLimitSun = feeCeiling.Int64() - bandwidth
		request.From = leg.FromAddress
		request.To = plan.TreasuryAddress
		request.Contract = &contract
		request.AmountSun = new(big.Int).Set(amount)

		// The builder re-encodes calldata from To and AmountSun; it must match the priced bytes.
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

// A token leg's call as read before the locks, and its ceiling at today's prices.
type tronTokenLegCall struct {
	calldata []byte
	quote    int64
}

// Read unlocked so the node is asked outside the transaction; stillPriced re-proves the call against the locked leg.
func (s *ExecutionStore) quoteTronTokenLeg(
	ctx context.Context, lease PreparationLease, network TronPlanningNetwork, prices TronFeePrices,
) (tronTokenLegCall, error) {
	var leg struct {
		Contract string `gorm:"column:contract"`
		Calldata []byte `gorm:"column:calldata"`
	}
	result := s.db.WithContext(ctx).Raw(`
		SELECT plan.token_contract_address AS contract, leg.calldata
		  FROM evm_sweep_erc20_plan_legs AS leg
		  JOIN evm_sweep_erc20_plans AS plan ON plan.id = leg.erc20_plan_id
		 WHERE leg.id = ? AND leg.blockchain_id = ?
	`, lease.PlanLegID, lease.BlockchainID).Scan(&leg)
	if result.Error != nil {
		return tronTokenLegCall{}, fmt.Errorf("read the TRC-20 sweep leg's call: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return tronTokenLegCall{}, ErrExecutionConflict
	}
	quote, err := sweeps.QuoteTronTRC20Transfer(ctx, network.node, prices, lease.SourceAddress, leg.Contract, leg.Calldata)
	if err != nil {
		return tronTokenLegCall{}, err
	}
	return tronTokenLegCall{calldata: leg.Calldata, quote: quote}, nil
}

// Past its ceiling the leg would run out of energy and burn its whole fee limit. A first leg re-plans at today's
// price; one behind its top-up, which the schema keeps from ending, waits the rise out.
func (call tronTokenLegCall) stillPriced(leg *models.EVMSweepERC20PlanLeg) error {
	if leg == nil || leg.Kind != models.EVMSweepERC20PlanLegKindTokenTransfer {
		return nil
	}
	if !bytes.Equal(leg.Calldata, call.calldata) {
		return ErrExecutionConflict
	}
	if big.NewInt(call.quote).Cmp(leg.MaximumFeeAtomic.Coefficient()) <= 0 {
		return nil
	}
	if leg.DependsOnLegID != nil {
		return ErrTokenLegAboveItsCeiling
	}
	return ErrStalePlanEvidence
}

// The sidecar supplies the full reference block number: the signed bytes carry only its low two bytes.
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
	// The expiry proof reads the sidecar's expiration, so it must equal the one in the signed bytes.
	if !verified.Parameters().Expiration.Equal(row.SidecarExpiration) {
		return PreparedSweepAttempt{}, false, fmt.Errorf(
			"%w: the Tron sidecar expiration disagrees with the signed bytes",
			ErrExecutionConflict,
		)
	}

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
