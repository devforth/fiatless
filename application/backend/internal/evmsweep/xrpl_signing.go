package evmsweep

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"fiatless/internal/xrploutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// xrplSweepSerializer names the encoder that produced the persisted bytes; the
// same spelling the withdrawal lane records, because it is the same encoder.
const xrplSweepSerializer = "xrpl-binary-v1"

// XRPLSignedSweep is one signed consolidation, blob already decoded from
// rippled's hex, in the form the persistence step needs.
type XRPLSignedSweep struct {
	// WireBytes are the exact bytes a rebroadcast must send.
	WireBytes []byte
	// TxHash is 0x-prefixed lowercase hex, re-derived from WireBytes.
	TxHash string
	// AccountSequence and LastLedgerSequence are the replay fence, pinned into
	// the intent's identity document (which validate_new_evm_sweep_signed_intent
	// reads) and into the typed sidecar (which a no-send proof reads).
	AccountSequence    uint32
	LastLedgerSequence uint32
	// SignedAtLedger is the validated ledger the sequence was read at. The
	// sidecar's CHECK requires the window to be ahead of it.
	SignedAtLedger uint32
	FeeDrops       int64
	SourceAddress  string
}

// sha256Digest is the digest the intent row stores beside the bytes.
func (signed XRPLSignedSweep) sha256Digest() [sha256.Size]byte {
	return sha256.Sum256(signed.WireBytes)
}

// XRPLSigningInput is everything the persistence step needs that it cannot
// derive.
type XRPLSigningInput struct {
	Signed XRPLSignedSweep
	// KeyReference and KeyVersion identify the signing key without revealing it.
	KeyReference string
	KeyVersion   string
	// ProviderID labels the node the initial broadcast attempt goes through.
	ProviderID string
}

// xrplSignedAttemptEvidence is what the caller must carry into
// PreparedSweepAttempt; both fields are required by validInitialBroadcastAttempt.
type xrplSignedAttemptEvidence struct {
	SignedAt               time.Time
	NonceStateID           uuid.UUID
	AllocationFencingToken int64
}

// persistXRPLSignedAttempt writes every durable row one signature produces,
// in the order the schema requires (the same as the other families, since
// later guards read earlier rows): evm_account_nonce_states FOR UPDATE (the
// lock, not the nonce, serialises two signers of one address);
// evm_sweep_nonce_allocations 'allocated' (allocate_evm_sweep_account_nonce
// assigns a NULL nonce for an r-address, so the real sequence lives in the
// sidecar); the signed intent with protocol='xrpl'; the xrpl sidecar, which is
// the row a no-send proof reads; the allocation 'signed'; the broadcast
// attempt 'started'. No execution status update: the claim committed
// 'signing', and the reclaim predicate keys off these evidence rows.
func persistXRPLSignedAttempt(
	tx *gorm.DB,
	ids deterministicExecutionIDs,
	lease PreparationLease,
	execution preparationExecutionRow,
	input XRPLSigningInput,
) (xrplSignedAttemptEvidence, error) {
	if err := validXRPLSigningInput(input, execution); err != nil {
		return xrplSignedAttemptEvidence{}, err
	}

	// XRPL has no pending nonce; ck_evm_account_nonce_states_next and _observed
	// still need a number, and zero is the only one that cannot be mistaken for
	// a real cursor. GREATEST() in the upsert leaves any existing value alone.
	observation := PendingNonceObservation{
		PendingNonce:  0,
		BlockchainID:  execution.BlockchainID,
		SourceAddress: execution.SourceAddress,
		ProviderID:    input.ProviderID,
	}

	nonceStateID, err := upsertPreparationNonceState(tx, execution, observation)
	if err != nil {
		return xrplSignedAttemptEvidence{}, err
	}
	nonce, allocationFence, err := insertPreparationNonceAllocation(
		tx, ids, lease, execution, nonceStateID, observation,
	)
	if err != nil {
		return xrplSignedAttemptEvidence{}, err
	}
	// A nonce here means the trigger saw an EVM-shaped address: the allocation
	// and this signature disagree about their chain.
	if nonce != nil {
		return xrplSignedAttemptEvidence{}, fmt.Errorf(
			"%w: an XRPL sweep allocation was assigned nonce %d",
			ErrExecutionConflict, *nonce,
		)
	}
	if allocationFence <= 0 {
		return xrplSignedAttemptEvidence{}, ErrExecutionConflict
	}

	// Database clock: the intent and the sidecar carry CHECKs tying their
	// timestamps to created_at, which defaults to the database's clock.
	signedAt, err := loadPlanningDatabaseTime(tx)
	if err != nil {
		return xrplSignedAttemptEvidence{}, err
	}

	identity, err := marshalXRPLProtocolIdentity(input.Signed)
	if err != nil {
		return xrplSignedAttemptEvidence{}, err
	}
	digest := input.Signed.sha256Digest()
	if err := insertPreparationSignedIntent(tx, ids, lease, signedIntentRow{
		Protocol:         XRPLProfile.Namespace,
		Serializer:       xrplSweepSerializer,
		ProtocolIdentity: identity,
		TxHash:           input.Signed.TxHash,
		WireBytes:        input.Signed.WireBytes,
		SHA256:           digest,
		KeyReference:     input.KeyReference,
		KeyVersion:       input.KeyVersion,
		SignedAt:         signedAt,
	}); err != nil {
		return xrplSignedAttemptEvidence{}, err
	}
	if err := insertXRPLSweepIntentSidecar(tx, ids, lease, input.Signed); err != nil {
		return xrplSignedAttemptEvidence{}, err
	}
	if err := markPreparationNonceSigned(tx, ids, lease, signedAt); err != nil {
		return xrplSignedAttemptEvidence{}, err
	}
	if err := insertPreparationBroadcastAttempt(
		tx, ids, lease, observation, signedAt,
	); err != nil {
		return xrplSignedAttemptEvidence{}, err
	}
	return xrplSignedAttemptEvidence{
		SignedAt:               signedAt,
		NonceStateID:           nonceStateID,
		AllocationFencingToken: allocationFence,
	}, nil
}

// insertXRPLSweepIntentSidecar writes the typed protocol record a no-send
// proof reads: last_ledger_sequence as a BIGINT, since the JSONB copy's
// `->> 'last_ledger_sequence'` compares as text, where '9' sorts after '10'.
func insertXRPLSweepIntentSidecar(
	tx *gorm.DB,
	ids deterministicExecutionIDs,
	lease PreparationLease,
	signed XRPLSignedSweep,
) error {
	result := tx.Exec(`
		INSERT INTO xrpl_sweep_transaction_intents (
			signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id,
			source_address, account_sequence, signed_at_ledger, last_ledger_sequence,
			fee_drops, transaction_hash
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, ids.SignedIntentID, lease.ExecutionID, lease.BlockchainID,
		signed.SourceAddress, int64(signed.AccountSequence),
		int64(signed.SignedAtLedger), int64(signed.LastLedgerSequence),
		signed.FeeDrops, signed.TxHash)
	if result.Error != nil {
		return fmt.Errorf("insert XRPL sweep intent sidecar: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrExecutionConflict
	}
	return nil
}

// marshalXRPLProtocolIdentity renders the identity document
// validate_new_evm_sweep_signed_intent reads: account_sequence,
// last_ledger_sequence and a from_address equal to the allocation's;
// validate_new_xrpl_sweep_transaction_intent then compares the two sequences
// against the sidecar's columns as text.
func marshalXRPLProtocolIdentity(signed XRPLSignedSweep) ([]byte, error) {
	if signed.SourceAddress == "" || signed.AccountSequence == 0 ||
		signed.LastLedgerSequence == 0 {
		return nil, fmt.Errorf(
			"%w: the signed XRPL consolidation carries no usable replay fence",
			ErrExecutionSigning,
		)
	}
	encoded, err := json.Marshal(map[string]any{
		"kind":                 "xrpl_sweep_payment",
		"from_address":         signed.SourceAddress,
		"account_sequence":     signed.AccountSequence,
		"last_ledger_sequence": signed.LastLedgerSequence,
	})
	if err != nil {
		return nil, ErrExecutionSigning
	}
	return encoded, nil
}

// validXRPLSigningInput refuses an input that cannot produce a valid row
// before any statement runs, so a failure names the value, not a constraint.
func validXRPLSigningInput(
	input XRPLSigningInput,
	execution preparationExecutionRow,
) error {
	if input.KeyReference == "" || input.KeyVersion == "" {
		return errors.New("XRPL sweep signing requires a key reference and version")
	}
	if !validObservationProvider(input.ProviderID) {
		return errors.New("XRPL sweep signing requires a valid provider id")
	}
	signed := input.Signed
	// An XRPL transaction id is a 32-byte SHA-512Half, the same width as an EVM hash.
	if !matchesPOSIX(`^0x[0-9a-f]{64}$`, signed.TxHash) {
		return fmt.Errorf(
			"%w: XRPL sweep transaction hash %q is not 0x-prefixed 64 hex",
			ErrExecutionSigning, signed.TxHash,
		)
	}
	if len(signed.WireBytes) == 0 {
		return fmt.Errorf("%w: XRPL sweep signed bytes are empty", ErrExecutionSigning)
	}
	// The bytes are re-hashed: without it signed_transaction_bytes and tx_hash
	// are two independent claims, and settlement joins on one while a
	// rebroadcast sends the other.
	if err := xrploutbound.RequireBlobHash(signed.WireBytes, signed.TxHash); err != nil {
		return fmt.Errorf("%w: %v", ErrExecutionSigning, err)
	}
	if signed.FeeDrops <= 0 || signed.FeeDrops > xrplMaxFeeDrops {
		return fmt.Errorf(
			"%w: an XRPL consolidation fee of %d drops is not usable",
			ErrExecutionSigning, signed.FeeDrops,
		)
	}
	if signed.AccountSequence == 0 || signed.SignedAtLedger == 0 ||
		signed.LastLedgerSequence <= signed.SignedAtLedger {
		return fmt.Errorf(
			"%w: an XRPL consolidation must be signed into a ledger window ahead of "+
				"the validated head, got sequence %d in (%d, %d]",
			ErrExecutionSigning, signed.AccountSequence,
			signed.SignedAtLedger, signed.LastLedgerSequence,
		)
	}
	// On XRPL the account that signs also pays and is where the money leaves,
	// so one comparison covers all three.
	if !XRPLProfile.canonicalStoredAddress(signed.SourceAddress) ||
		signed.SourceAddress != execution.SourceAddress {
		return fmt.Errorf(
			"%w: an XRPL consolidation signed as %q but the execution names %q",
			ErrCustodyIdentity, signed.SourceAddress, execution.SourceAddress,
		)
	}
	return nil
}

// verifyPersistedXRPLSweep is the replay-side check: the transaction id is a
// hash of exactly these bytes, and the three copies of the replay fence (typed
// sidecar, JSONB identity, the lease's source) must agree, so a crash recovery
// never terminalises or re-broadcasts the wrong transaction.
//
// ponytail: does NOT decode the serialization to confirm amount and
// destination, as tronoutbound and solanaoutbound do; on the replay path the
// bytes were built from locked rows and nothing rewrites the column. Upgrade,
// if an issued-currency lane ever writes a second Amount shape here: decode
// with the SDK's binary-codec and compare against the plan the sidecar names.
func verifyPersistedXRPLSweep(
	wire []byte,
	txHash string,
	digest [sha256.Size]byte,
	identity map[string]any,
	expectedSource string,
	sidecarSource string,
	accountSequence uint32,
	lastLedgerSequence uint32,
) error {
	if err := xrploutbound.RequireBlobHash(wire, txHash); err != nil {
		return fmt.Errorf(
			"%w: persisted XRPL sweep bytes did not verify: %v",
			ErrExecutionConflict, err,
		)
	}
	if sha256.Sum256(wire) != digest {
		return fmt.Errorf(
			"%w: the persisted XRPL sweep digest does not cover its own bytes",
			ErrExecutionConflict,
		)
	}
	if sidecarSource != expectedSource {
		return fmt.Errorf(
			"%w: the XRPL sidecar records %s but the execution names %s",
			ErrExecutionConflict, sidecarSource, expectedSource,
		)
	}
	// The JSONB copy is checked against the sidecar, not the bytes (see the
	// ponytail note): if the two disagreed, a no-send proof would fire against
	// a window the intent does not have.
	if documentString(identity, "from_address") != expectedSource ||
		documentUint64(identity, "account_sequence") != uint64(accountSequence) ||
		documentUint64(identity, "last_ledger_sequence") != uint64(lastLedgerSequence) {
		return fmt.Errorf(
			"%w: the XRPL sidecar disagrees with the signed intent's identity",
			ErrExecutionConflict,
		)
	}
	return nil
}
