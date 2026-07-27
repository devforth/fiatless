package evmsweep

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"fiatless/internal/tronoutbound"

	"github.com/google/uuid"

	"gorm.io/gorm"
)

// tronSweepSerializer names the exact encoder that produced the persisted bytes.
//
// It is the same value the withdrawal lane records, deliberately: both lanes
// serialize a Tron transaction with the same protobuf marshal, and a future
// decoder reading either row must not have to know which lane wrote it.
const tronSweepSerializer = "tron-protobuf-raw-v1"

// TronSigningInput is everything the persistence step needs that it cannot derive.
//
// The signed transaction is passed already built. That split is deliberate:
// building requires a node round trip for the reference block and a signer call,
// and neither may happen while this transaction holds the nonce cursor and the
// advisory address-lane lock.
type TronSigningInput struct {
	Signed tronoutbound.SignedTransaction
	// KeyReference and KeyVersion identify the key WITHOUT revealing it. The
	// intent row records them so a later audit can say which key signed without
	// the key ever having been stored.
	KeyReference string
	KeyVersion   string
	// ProviderID labels the node the initial broadcast attempt will be made
	// through.
	ProviderID string
}

// persistTronSignedAttempt writes every durable row one Tron sweep signature
// produces, in the order the schema requires.
//
// # The order is not arbitrary
//
// It mirrors the EVM path exactly, because the guards it relies on are the same
// ones and several of them read rows written earlier in the sequence:
//
//  1. evm_account_nonce_states — taken FOR UPDATE first. That lock, not the nonce
//     value, is what serialises two workers signing from one address, so a
//     nonce-less chain needs it just as much. The row is shared with the
//     withdrawal lane and keyed by (blockchain, address), so both lanes contend
//     on the same row.
//  2. evm_sweep_nonce_allocations INSERT 'allocated'. Two BEFORE INSERT triggers
//     fire here: allocate_evm_sweep_account_nonce, which re-checks the signing
//     lease, the address match, the active fee hold and the address-lane
//     ownership; and the cross-family guard, which refuses a second non-terminal
//     allocation on the lane. The writer does not name nonce or
//     allocation_fencing_token -- it has no grant on them and the trigger assigns
//     both. For Tron the assigned nonce is NULL.
//  3. evm_sweep_signed_transaction_intents INSERT with protocol='tron'.
//     validate_new_evm_sweep_signed_intent's tron arm requires the identity
//     document to carry ref_block_number and expiration_ms, to carry a
//     from_address equal to the allocation's address, and the allocation to have
//     NO nonce.
//  4. tron_sweep_transaction_intents — the typed sidecar. This is the row
//     migration 36's expired_unsent proof reads: without it the exit is
//     unreachable, so a Tron sweep that signed could never release its fee hold.
//  5. evm_sweep_nonce_allocations UPDATE 'signed'.
//  6. evm_sweep_broadcast_attempts INSERT 'started'. It re-reads the lease owner
//     and fence out of the execution row inside the statement, so a stale
//     Go-side value cannot forge attempt provenance.
//
// No execution status update belongs here. status='signing' was committed by the
// claim, and the reclaim predicate keys off these evidence rows rather than off
// status -- writing a status here would break it.
func persistTronSignedAttempt(
	tx *gorm.DB,
	ids deterministicExecutionIDs,
	lease PreparationLease,
	execution preparationExecutionRow,
	input TronSigningInput,
) (tronSignedAttemptEvidence, error) {
	if err := validTronSigningInput(input, execution); err != nil {
		return tronSignedAttemptEvidence{}, err
	}

	// A Tron observation carries no pending nonce. Zero is the right value rather
	// than a placeholder: ck_evm_account_nonce_states_next and _observed are NOT
	// NULL and integral with next >= observed, so a nonce-less chain must still
	// write a number, and zero is the only one that cannot be mistaken for a
	// real cursor. GREATEST() in the upsert then leaves any existing value alone.
	observation := PendingNonceObservation{
		PendingNonce:  0,
		BlockchainID:  execution.BlockchainID,
		SourceAddress: execution.SourceAddress,
		ProviderID:    input.ProviderID,
	}

	nonceStateID, err := upsertPreparationNonceState(tx, execution, observation)
	if err != nil {
		return tronSignedAttemptEvidence{}, err
	}
	nonce, allocationFence, err := insertPreparationNonceAllocation(
		tx, ids, lease, execution, nonceStateID, observation,
	)
	if err != nil {
		return tronSignedAttemptEvidence{}, err
	}
	// The trigger must NOT have assigned a nonce. If it did, the address it saw
	// was account-model shaped, which means the allocation and this signature
	// disagree about what chain they are on -- and the signature carries no nonce
	// to honour the burned slot.
	if nonce != nil {
		return tronSignedAttemptEvidence{}, fmt.Errorf(
			"%w: a Tron sweep allocation was assigned nonce %d",
			ErrExecutionConflict, *nonce,
		)
	}
	if allocationFence <= 0 {
		return tronSignedAttemptEvidence{}, ErrExecutionConflict
	}

	// The clock comes from the database, inside this transaction. Both the intent
	// and the sidecar carry a CHECK tying their timestamps to created_at within
	// ten minutes, and created_at defaults to the database's clock -- so a
	// worker's own time.Now() would fail whenever the hosts drifted apart.
	signedAt, err := loadPlanningDatabaseTime(tx)
	if err != nil {
		return tronSignedAttemptEvidence{}, err
	}

	identity, err := marshalTronProtocolIdentity(input.Signed)
	if err != nil {
		return tronSignedAttemptEvidence{}, err
	}
	if err := insertPreparationSignedIntent(tx, ids, lease, signedIntentRow{
		Protocol:         "tron",
		Serializer:       tronSweepSerializer,
		ProtocolIdentity: identity,
		TxHash:           input.Signed.TxHash(),
		WireBytes:        input.Signed.WireBytes(),
		SHA256:           input.Signed.SHA256(),
		KeyReference:     input.KeyReference,
		KeyVersion:       input.KeyVersion,
		SignedAt:         signedAt,
	}); err != nil {
		return tronSignedAttemptEvidence{}, err
	}
	if err := insertTronSweepIntentSidecar(tx, ids, lease, input.Signed); err != nil {
		return tronSignedAttemptEvidence{}, err
	}
	if err := markPreparationNonceSigned(tx, ids, lease, signedAt); err != nil {
		return tronSignedAttemptEvidence{}, err
	}
	if err := insertPreparationBroadcastAttempt(
		tx, ids, lease, observation, signedAt,
	); err != nil {
		return tronSignedAttemptEvidence{}, err
	}
	return tronSignedAttemptEvidence{
		SignedAt:               signedAt,
		NonceStateID:           nonceStateID,
		AllocationFencingToken: allocationFence,
	}, nil
}

// tronSignedAttemptEvidence is what the caller must carry into
// PreparedSweepAttempt.
//
// The nonce-state id and the allocation fence were computed here and then
// thrown away, and the caller built a PreparedSweepAttempt without them. That is
// not cosmetic: validInitialBroadcastAttempt requires both
// (broadcast_lifecycle.go:1512-1514), so BroadcastInitial refused EVERY freshly
// signed Tron sweep with ErrInvalidInitialBroadcast -- before making any node
// call, and reported as an invalid broadcast rather than as missing evidence.
type tronSignedAttemptEvidence struct {
	SignedAt               time.Time
	NonceStateID           uuid.UUID
	AllocationFencingToken int64
}

// insertTronSweepIntentSidecar writes the typed protocol record.
//
// This row is the whole reason migration 36's expired_unsent exit can exist. The
// exit's no-send proof compares `expiration` against clock_timestamp(), and a
// TIMESTAMPTZ column is the only form that comparison can take -- the same value
// is present in the intent's protocol_identity JSONB, but a predicate over
// `->> 'expiration_ms'` compares text.
//
// Every value comes from Parameters(), never from the caller's own idea of what
// it signed. Parameters() is returned by the builder from the transaction it
// actually produced, so the sidecar cannot describe different bytes than the ones
// persisted alongside it -- and the sidecar's insert trigger additionally proves
// the hash matches the intent's.
func insertTronSweepIntentSidecar(
	tx *gorm.DB,
	ids deterministicExecutionIDs,
	lease PreparationLease,
	signed tronoutbound.SignedTransaction,
) error {
	parameters := signed.Parameters()
	// Parameters() does NOT deep-copy: RefBlockBytes and RefBlockHash share slice
	// headers with the SignedTransaction. Copying here keeps this statement's
	// arguments independent of anything a later caller does to that struct.
	refBlockBytes := append([]byte(nil), parameters.RefBlockBytes...)
	refBlockHash := append([]byte(nil), parameters.RefBlockHash...)
	if len(refBlockBytes) != 2 || len(refBlockHash) != 8 {
		return fmt.Errorf(
			"%w: Tron reference block bytes are %d/%d, want 2/8",
			ErrExecutionConflict, len(refBlockBytes), len(refBlockHash),
		)
	}
	result := tx.Exec(`
		INSERT INTO tron_sweep_transaction_intents (
			signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id,
			ref_block_number, ref_block_bytes, ref_block_hash,
			transaction_timestamp, expiration, transaction_hash, fee_limit_sun
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, ids.SignedIntentID, lease.ExecutionID, lease.BlockchainID,
		parameters.RefBlockNumber, refBlockBytes, refBlockHash,
		parameters.TransactionTimestamp, parameters.Expiration,
		signed.TxHash(), parameters.FeeLimitSun)
	if result.Error != nil {
		return fmt.Errorf("insert Tron sweep intent sidecar: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrExecutionConflict
	}
	return nil
}

// marshalTronProtocolIdentity renders the identity document the migration-35
// trigger reads.
//
// The map comes from the builder, which assembles it from the transaction it
// produced -- including a from_address recovered from the signature rather than
// copied from the request. The trigger requires ref_block_number, expiration_ms
// and a from_address equal to the allocation's address, so this document is not
// decoration: it is what proves the persisted bytes belong to the lane that
// allocated them.
func marshalTronProtocolIdentity(
	signed tronoutbound.SignedTransaction,
) ([]byte, error) {
	identity := signed.ProtocolIdentity()
	if err := requireTronIdentityKeys(identity); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return nil, ErrExecutionSigning
	}
	return encoded, nil
}

// validTronSigningInput refuses an input that cannot produce a valid row before
// any statement runs, so a failure names the missing value rather than a
// constraint.
func validTronSigningInput(
	input TronSigningInput,
	execution preparationExecutionRow,
) error {
	if input.KeyReference == "" || input.KeyVersion == "" {
		return errors.New("Tron sweep signing requires a key reference and version")
	}
	if !validObservationProvider(input.ProviderID) {
		return errors.New("Tron sweep signing requires a valid provider id")
	}
	if !matchesPOSIX(`^0x[0-9a-f]{64}$`, input.Signed.TxHash()) {
		return fmt.Errorf(
			"%w: Tron sweep transaction hash %q is not 0x-prefixed 64 hex",
			ErrExecutionSigning, input.Signed.TxHash(),
		)
	}
	if len(input.Signed.WireBytes()) == 0 {
		return fmt.Errorf("%w: Tron sweep signed bytes are empty", ErrExecutionSigning)
	}
	// The signed transaction must spend from the address the execution row names.
	// The builder derives its `from` from the signer, not from the request, so
	// this is the check that the resolved key belongs to this item.
	parameters := input.Signed.Parameters()
	if parameters.SourceAddress != execution.SourceAddress {
		return fmt.Errorf(
			"%w: Tron sweep signed from %q but the execution names %q",
			ErrCustodyIdentity, parameters.SourceAddress, execution.SourceAddress,
		)
	}
	if !TronProfile.canonicalStoredAddress(parameters.SourceAddress) {
		return fmt.Errorf(
			"%w: Tron sweep source %q is not a canonical Tron address",
			ErrCustodyIdentity, parameters.SourceAddress,
		)
	}
	// The expiration is what makes the expired_unsent exit sound. A signature
	// whose window has already closed could never be broadcast, and persisting it
	// would create evidence of a send that cannot happen.
	if !parameters.Expiration.After(parameters.TransactionTimestamp) {
		return fmt.Errorf(
			"%w: Tron sweep expiration %s is not after its timestamp %s",
			ErrExecutionSigning, parameters.Expiration, parameters.TransactionTimestamp,
		)
	}
	return nil
}

// requireTronIdentityKeys refuses a document the migration-35 trigger would.
//
// A present-but-nil value is as useless as an absent key: the trigger tests
// `protocol_identity ->> 'x' IS NULL`, which a JSON null satisfies. Checking here
// rather than letting the trigger catch it matters because by trigger time the
// allocation row is already written, so the whole transaction rolls back and the
// worker retries into the same wall.
func requireTronIdentityKeys(identity map[string]any) error {
	for _, required := range []string{"ref_block_number", "expiration_ms", "from_address"} {
		value, present := identity[required]
		if !present || value == nil {
			return fmt.Errorf(
				"%w: Tron protocol identity is missing %s",
				ErrExecutionSigning, required,
			)
		}
	}
	return nil
}
