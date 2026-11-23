package evmsweep

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/models"
	"fiatless/internal/xrploutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ~80 s: shorter drops the plan under congestion, longer delays the no-send proof that frees a hold.
const xrplSweepLedgerWindow = uint32(20)

// Locks session, item, execution in ClaimPreparation's order; node calls happen before the transaction.
// The ledger window is set here, not autofilled, so the exact window is recorded.
func (s *ExecutionStore) PrepareXRPLSignedAttempt(
	ctx context.Context,
	lease PreparationLease,
	network XRPLPlanningNetwork,
) (*PreparedSweepAttempt, error) {
	if s == nil || s.db == nil || ctx == nil || !validPreparationLease(lease) {
		return nil, errors.New("invalid XRPL sweep signed preparation")
	}
	if nilInterface(s.xrplResolver) {
		return nil, errors.New("XRPL sweep preparation requires an XRPL signer resolver")
	}
	if lease.BlockchainID != network.blockchainID || nilInterface(network.node) {
		return nil, errors.New("XRPL sweep preparation network does not match the lease")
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
	var resolved ResolvedXRPLSourceSigner
	var reading XRPLAccountReading
	if !signedAlready {
		preIdentity, err = s.loadCustodyIdentity(ctx, lease)
		if err != nil {
			return nil, normalizeExecutionError(err)
		}
		resolved, err = s.xrplResolver.ResolveXRPLSourceSigner(ctx, preIdentity)
		if err != nil {
			return nil, normalizeExecutionError(err)
		}
		// Read fresh, not reused from the observation: a consumed sequence fails tefPAST_SEQ after the hold.
		reading, err = network.node.AccountAtValidatedLedger(ctx, lease.SourceAddress)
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
			tx, s.policies.current(), lease, session, preIdentity, signedAlready,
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

		replayed, found, err := loadPersistedXRPLSweepAttempt(
			tx, lease, ids, authority.Execution.SourceAddress, authority.Evidence.nativePlan,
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
		now, err := loadPlanningDatabaseTime(tx)
		if err != nil {
			return err
		}
		if err := validateFreshPreparationPlan(tx, session, authority, now); err != nil {
			return err
		}

		start, err := xrploutbound.WindowStart(tx, lease.BlockchainID, reading.ValidatedLedger)
		if errors.Is(err, xrploutbound.ErrLedgerAheadOfScanner) {
			applog.L().Warn("an XRPL sweep leg waits for the scanner to read up to its node's validated ledger",
				"network_id", lease.BlockchainID, "error", err)
			return fmt.Errorf("%w: %v", ErrCheckpointUnavailable, err)
		}
		if err != nil {
			return err
		}
		payment, plan, err := xrplSweepPayment(authority, resolved, reading, start, network)
		if err != nil {
			return err
		}
		blob, hash, err := resolved.signerFor().Sign(payment)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrExecutionSigning, err)
		}
		signed, err := decodeXRPLSignedSweep(blob, hash, plan)
		if err != nil {
			return err
		}
		evidence, err := persistXRPLSignedAttempt(
			tx, ids, lease, authority.Execution, XRPLSigningInput{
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
			TxHash:                  signed.TxHash,
			SignedTransactionSHA256: signed.sha256Digest(),
			signedTransactionBytes:  signed.WireBytes,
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

type xrplSweepPlan struct {
	source             string
	destination        string
	amountDrops        int64
	accountSequence    uint32
	signedAtLedger     uint32
	lastLedgerSequence uint32
	feeDrops           int64
}

func xrplSweepPayment(
	authority preparationAuthority,
	resolved ResolvedXRPLSourceSigner,
	reading XRPLAccountReading,
	windowStart uint32,
	network XRPLPlanningNetwork,
) (map[string]any, xrplSweepPlan, error) {
	if authority.Evidence.erc20Plan != nil {
		return nil, xrplSweepPlan{}, fmt.Errorf(
			"%w: an XRPL consolidation has no token leg", ErrExecutionConflict,
		)
	}
	plan := authority.Evidence.nativePlan
	if plan == nil {
		return nil, xrplSweepPlan{}, fmt.Errorf(
			"%w: XRPL sweep signing has no native plan", ErrExecutionConflict,
		)
	}
	if plan.Outcome != models.EVMSweepNativePlanOutcomeTransfer {
		return nil, xrplSweepPlan{}, fmt.Errorf(
			"%w: a %s XRPL plan has nothing to sign", ErrExecutionConflict, plan.Outcome,
		)
	}
	if plan.FeeMode != xrplDropsFeeMode {
		return nil, xrplSweepPlan{}, fmt.Errorf(
			"%w: an XRPL plan priced as %s cannot be signed for XRPL",
			ErrExecutionConflict, plan.FeeMode,
		)
	}
	// Re-proved against the locked row: the SDK signs whatever Account it is handed.
	if resolved.Address() != authority.Execution.SourceAddress {
		return nil, xrplSweepPlan{}, ErrCustodyIdentity
	}
	if authority.Execution.DestinationAddress != plan.DestinationAddress {
		return nil, xrplSweepPlan{}, ErrExecutionConflict
	}
	if plan.SourceAddress != authority.Execution.SourceAddress ||
		plan.DestinationAddress == plan.SourceAddress {
		return nil, xrplSweepPlan{}, ErrExecutionConflict
	}

	amount, err := xrplDropAmount(plan.AmountAtomic.Coefficient())
	if err != nil {
		return nil, xrplSweepPlan{}, err
	}
	feeDrops, err := xrplDropAmount(plan.MaximumFeeAtomic.Coefficient())
	if err != nil {
		return nil, xrplSweepPlan{}, err
	}
	// Must equal the fee the hold was sized from: larger overdraws it, smaller may queue forever.
	if feeDrops != network.feeDrops {
		return nil, xrplSweepPlan{}, fmt.Errorf(
			"%w: the plan reserved %d drops of fee but this network offers %d",
			ErrExecutionConflict, feeDrops, network.feeDrops,
		)
	}
	// Re-checked on the live reading: a trust line created since planning raises the reserve.
	spend := new(big.Int).Add(big.NewInt(amount), big.NewInt(feeDrops))
	remaining := new(big.Int).Sub(big.NewInt(reading.BalanceDrops), spend)
	if remaining.Cmp(big.NewInt(reading.ReserveDrops())) < 0 {
		return nil, xrplSweepPlan{}, fmt.Errorf(
			"%w: signing would leave %s drops against a %d drop reserve",
			ErrXRPLReserveGrew, remaining, reading.ReserveDrops(),
		)
	}

	if reading.Sequence == 0 || reading.ValidatedLedger == 0 {
		return nil, xrplSweepPlan{}, fmt.Errorf(
			"%w: the XRPL node reported no sequence or validated ledger",
			ErrExecutionSigning,
		)
	}
	lastLedger := uint64(windowStart) + uint64(xrplSweepLedgerWindow)
	if lastLedger > uint64(xrplMaxLedgerIndex) {
		return nil, xrplSweepPlan{}, fmt.Errorf(
			"%w: an XRPL ledger window ending at %d is beyond the protocol's range",
			ErrExecutionSigning, lastLedger,
		)
	}

	sweep := xrplSweepPlan{
		source:             authority.Execution.SourceAddress,
		destination:        plan.DestinationAddress,
		amountDrops:        amount,
		accountSequence:    reading.Sequence,
		signedAtLedger:     windowStart,
		lastLedgerSequence: uint32(lastLedger),
		feeDrops:           feeDrops,
	}
	return xrplSweepPaymentFields(sweep.source, sweep.destination, sweep.amountDrops,
		sweep.feeDrops, sweep.accountSequence, sweep.lastLedgerSequence), sweep, nil
}

func decodeXRPLSignedSweep(
	blob, hash string, plan xrplSweepPlan,
) (XRPLSignedSweep, error) {
	if blob == "" || hash == "" {
		return XRPLSignedSweep{}, fmt.Errorf(
			"%w: the XRPL signer returned no blob or no hash", ErrExecutionSigning,
		)
	}
	raw, err := hex.DecodeString(blob)
	if err != nil {
		return XRPLSignedSweep{}, fmt.Errorf(
			"%w: the XRPL signer returned a non-hex blob: %v", ErrExecutionSigning, err,
		)
	}
	derived, err := xrploutbound.HashSignedBlob(raw)
	if err != nil {
		return XRPLSignedSweep{}, fmt.Errorf("%w: %v", ErrExecutionSigning, err)
	}
	if derived != xrploutbound.NormalizeHash(hash) {
		return XRPLSignedSweep{}, fmt.Errorf(
			"%w: the XRPL signer's hash does not cover the bytes it returned",
			ErrExecutionSigning,
		)
	}
	return XRPLSignedSweep{
		WireBytes:          raw,
		TxHash:             derived,
		AccountSequence:    plan.accountSequence,
		LastLedgerSequence: plan.lastLedgerSequence,
		SignedAtLedger:     plan.signedAtLedger,
		FeeDrops:           plan.feeDrops,
		SourceAddress:      plan.source,
		DestinationAddress: plan.destination,
		AmountDrops:        plan.amountDrops,
	}, nil
}

// Int64() on a wider value wraps, which would sign a small or negative amount.
func xrplDropAmount(amount *big.Int) (int64, error) {
	if amount == nil || amount.Sign() <= 0 {
		return 0, fmt.Errorf(
			"%w: an XRPL sweep amount is not positive", ErrExecutionConflict,
		)
	}
	if !amount.IsInt64() || amount.Int64() > xrplTotalSupplyDrops {
		return 0, fmt.Errorf(
			"%w: an XRPL sweep amount of %s drops is outside the protocol's supply",
			ErrExecutionConflict, amount,
		)
	}
	return amount.Int64(), nil
}

// Not the shared loaders: they parse a nonce (NULL here) or join other families' sidecars.
func loadPersistedXRPLSweepAttempt(
	tx *gorm.DB,
	lease PreparationLease,
	ids deterministicExecutionIDs,
	expectedSourceAddress string,
	plan *models.EVMSweepNativePlan,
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
		SidecarSource           string    `gorm:"column:source_address"`
		AccountSequence         int64     `gorm:"column:account_sequence"`
		LastLedgerSequence      int64     `gorm:"column:last_ledger_sequence"`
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
		       sidecar.source_address, sidecar.account_sequence,
		       sidecar.last_ledger_sequence,
		       attempt.id AS attempt_id, attempt.attempt_token,
		       attempt.attempt_number, attempt.provider, attempt.started_at
		  FROM evm_sweep_signed_transaction_intents AS intent
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_sweep_nonce_allocation_id
		   AND allocation.evm_sweep_leg_execution_id = intent.evm_sweep_leg_execution_id
		   AND allocation.blockchain_id = intent.blockchain_id
		  JOIN xrpl_sweep_transaction_intents AS sidecar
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
			fmt.Errorf("load persisted XRPL sweep attempt: %w", result.Error)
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
		row.Serializer != xrplSweepSerializer ||
		row.Protocol != XRPLProfile.Namespace {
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
	if row.AccountSequence <= 0 || row.AccountSequence > xrplMaxLedgerIndex ||
		row.LastLedgerSequence <= 0 || row.LastLedgerSequence > xrplMaxLedgerIndex {
		return PreparedSweepAttempt{}, false, ErrExecutionConflict
	}

	var identity map[string]any
	if err := json.Unmarshal([]byte(row.ProtocolIdentity), &identity); err != nil {
		return PreparedSweepAttempt{}, false, ErrExecutionConflict
	}
	var digest [sha256.Size]byte
	copy(digest[:], row.SignedTransactionSHA256)
	if err := verifyPersistedXRPLSweep(
		row.SignedTransactionBytes, row.TxHash, digest, identity,
		expectedSourceAddress, row.SidecarSource,
		uint32(row.AccountSequence), uint32(row.LastLedgerSequence), plan,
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
