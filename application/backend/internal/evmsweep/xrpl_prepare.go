package evmsweep

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/xrploutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// xrplSweepLedgerWindow is how many ledgers a signed consolidation stays
// includable for.
//
// It is a deployment constant rather than a knob for the same reason Tron's
// expiration window is, and it is load bearing in two opposite directions. Too
// short and the transaction expires before a congested network includes it,
// wasting the plan. Too long and a no-send proof -- which is what releases a
// wedged fee hold -- cannot fire for that long, so the project's balance stays
// understated.
//
// Twenty ledgers is about eighty seconds at XRPL's four-second cadence, which is
// the same window the withdrawal lane offers by default and is well inside
// migration 44's ceiling of 256.
const xrplSweepLedgerWindow = uint32(20)

// PrepareXRPLSignedAttempt signs one XRP consolidation and commits the evidence.
//
// It is the XRPL twin of PrepareSignedAttempt, PrepareTronSignedAttempt and
// PrepareSolanaSignedAttempt, and it shares their locking wholesale through
// lockPreparationAuthority -- so all four take session, item and execution in the
// same order as ClaimPreparation and cannot deadlock against each other.
//
// What is genuinely different:
//
//   - ONE KEY. An XRPL Payment names one account, which signs it and burns its
//     fee. The treasury is only the destination and contributes no signature, so
//     unlike Solana there is no second identity to resolve and no second role to
//     keep straight.
//   - THE ACCOUNT SEQUENCE replaces the shared nonce column, and it is read from
//     the node BEFORE the fenced transaction opens, for the same reason key
//     resolution is: a node round trip while holding the nonce cursor and the
//     advisory address-lane lock lets concurrent workers exhaust the pool and
//     self-deadlock.
//   - THE LEDGER WINDOW is what later makes a non-inclusion PROVABLE. It is
//     chosen here rather than autofilled, because the SDK's Autofill would pick
//     its own and this lane has to record the exact window it signed.
//   - THE TIMESTAMPS come from the DATABASE clock inside the transaction, because
//     the intent carries a CHECK tying them to created_at.
//
// Only XRP is signed here. An issued currency cannot reach this path at all: it
// is amount_model 'xrpl_decimal' with NULL decimals, which no sweep selector
// admits, and sweepableStandards refuses the standard by omission.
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
		// The node call, outside the fenced transaction. Its answer is validated
		// inside, against the identity the locks confirm.
		//
		// The SEQUENCE is read here and not reused from the observation, and that
		// is deliberate: an observation may be minutes old, and a sequence the
		// chain has since consumed produces a transaction the network refuses as
		// tefPAST_SEQ after the fee hold is already taken.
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

		replayed, found, err := loadPersistedXRPLSweepAttempt(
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
			// without a key resolved for this exact identity; retry instead.
			return ErrExecutionUnavailable
		}

		payment, plan, err := xrplSweepPayment(authority, resolved, reading, network)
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

// xrplSweepPlan is the fence and the amounts one signing commits to, carried
// from the builder to the decoder so the sidecar cannot describe a different
// transaction than the one that was signed.
type xrplSweepPlan struct {
	source             string
	accountSequence    uint32
	signedAtLedger     uint32
	lastLedgerSequence uint32
	feeDrops           int64
}

// xrplSweepPayment builds the Payment from the locked plan.
//
// Every value comes from a row this transaction holds a lock on, never from the
// caller: the amount and the destination from the immutable plan, the source
// from the execution, the sequence and the ledger window from the node reading
// validated here. That is what makes the signature a commitment to the plan
// rather than to whatever the worker believed.
//
// There is deliberately no SendMax and no partial-payment flag, exactly as on
// the withdrawal path: both would let the ledger deliver less than the value
// here, and this lane's accounting says the treasury received exactly what was
// planned. There is no DestinationTag either -- the treasury is this
// deployment's own account, not a hosted wallet that routes by tag.
func xrplSweepPayment(
	authority preparationAuthority,
	resolved ResolvedXRPLSourceSigner,
	reading XRPLAccountReading,
	network XRPLPlanningNetwork,
) (map[string]any, xrplSweepPlan, error) {
	// An XRPL consolidation is always a native Payment. An erc20 plan reaching
	// here is a plan from another family wearing this one's clothes -- and since
	// no XRPL issued asset can become a sweep item, it can only be that.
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
	// The signer must be the execution's source. The resolver already proved the
	// derived address matches the identity; this re-proves it against the row the
	// lock confirmed, because the SDK signs whatever Account it is handed.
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
	// The fee actually signed must be the one the hold was sized from. Signing a
	// larger fee than was reserved overdraws the hold; signing a smaller one
	// leaves the transaction below the open-ledger cost and it queues forever.
	if feeDrops != network.feeDrops {
		return nil, xrplSweepPlan{}, fmt.Errorf(
			"%w: the plan reserved %d drops of fee but this network offers %d",
			ErrExecutionConflict, feeDrops, network.feeDrops,
		)
	}
	// THE RESERVE, restated at the signing boundary. The database already refused
	// a plan whose retain fell short, and this is the same rule asked of the
	// numbers actually being signed: what the account gives up is amount + fee,
	// and what is left must still cover the reserve that reading reports NOW.
	//
	// It is checked against the LIVE reading rather than the recorded one on
	// purpose. A trust line created between planning and signing raises the
	// reserve, and this is the last moment before the money moves at which that
	// can be noticed.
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
	lastLedger := uint64(reading.ValidatedLedger) + uint64(xrplSweepLedgerWindow)
	if lastLedger > uint64(xrplMaxLedgerIndex) {
		return nil, xrplSweepPlan{}, fmt.Errorf(
			"%w: an XRPL ledger window ending at %d is beyond the protocol's range",
			ErrExecutionSigning, lastLedger,
		)
	}

	payment := map[string]any{
		"TransactionType": "Payment",
		"Account":         authority.Execution.SourceAddress,
		"Destination":     plan.DestinationAddress,
		// A drops STRING, like every XRP amount on the wire. A JSON number would
		// be a float64 in most decoders, and the protocol's total supply in drops
		// is past float64's exact integer range.
		"Amount":             strconv.FormatInt(amount, 10),
		"Fee":                strconv.FormatInt(feeDrops, 10),
		"Sequence":           reading.Sequence,
		"LastLedgerSequence": uint32(lastLedger),
	}
	return payment, xrplSweepPlan{
		source:             authority.Execution.SourceAddress,
		accountSequence:    reading.Sequence,
		signedAtLedger:     reading.ValidatedLedger,
		lastLedgerSequence: uint32(lastLedger),
		feeDrops:           feeDrops,
	}, nil
}

// decodeXRPLSignedSweep turns the signer's hex blob into the durable form.
//
// The hash is RE-DERIVED from the decoded bytes rather than taken from the
// signer, and then compared against what the signer claimed. Both halves matter:
// deriving is what binds the stored bytes to the stored id, and comparing is
// what catches an SDK that hashed something other than what it returned.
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
	}, nil
}

// xrplDropAmount narrows a stored atomic amount to the int64 a drops field
// carries.
//
// The guard is not decoration. Coefficient().Int64() on a wider value is
// undefined and in practice wraps, which would sign a small or negative amount
// while every address check still passed. Refusing is the only safe answer, and
// the protocol's own supply is the real ceiling rather than int64's.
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

// loadPersistedXRPLSweepAttempt replays committed evidence, re-deriving the
// transaction id from the stored bytes rather than trusting the row's summary of
// itself.
//
// It cannot reuse loadPersistedSweepAttempt or its Tron and Solana twins: the
// first parses the allocation's nonce unconditionally (NULL here) and decodes
// protocol identity into the typed evmoutbound shape, and the others join
// sidecars an XRPL intent has no row in.
//
// The sidecar is joined for the SEQUENCE and the WINDOW. A decoder does exist --
// the SDK's binary-codec round-trips these bytes -- but decoding on every replay
// to recover two integers the writer already pinned is work with no reader: the
// typed columns are what a no-send proof compares against, as BIGINTs.
func loadPersistedXRPLSweepAttempt(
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
	// Every identifier must be the deterministic one, so a replay can never
	// return another lease's evidence.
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
	// An XRPL allocation must carry no nonce. One appearing here means the lane
	// burned a replay slot this signature knows nothing about.
	if row.Nonce != nil && *row.Nonce != "" {
		return PreparedSweepAttempt{}, false, ErrExecutionConflict
	}
	if len(row.SignedTransactionSHA256) != sha256.Size {
		return PreparedSweepAttempt{}, false, ErrExecutionConflict
	}
	// A replayed attempt must be as broadcastable as a fresh one. Both of these
	// were missing on the Tron path once, so a crash-and-retry produced an
	// attempt BroadcastInitial refused -- the recovery path was as unbroadcastable
	// as the path it was recovering.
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
		uint32(row.AccountSequence), uint32(row.LastLedgerSequence),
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
