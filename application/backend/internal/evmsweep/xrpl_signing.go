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

// xrplSweepSerializer names the exact encoder that produced the persisted bytes,
// so a future decoder knows how to read them without knowing which lane wrote
// the row. It is the same spelling the withdrawal lane records, because it is
// the same encoder.
const xrplSweepSerializer = "xrpl-binary-v1"

// XRPLSignedSweep is one signed consolidation, in the form the persistence step
// needs.
//
// The blob arrives already decoded. rippled's signer answers in HEX and the
// durable column holds BYTES, so somebody has to decode it exactly once -- and
// the caller is where the decode error can still be reported as a signing
// failure rather than as a corrupt row.
type XRPLSignedSweep struct {
	// WireBytes are the exact bytes a rebroadcast must send. They are the
	// decoding of the signer's blob, never a re-rendering of it.
	WireBytes []byte
	// TxHash is this deployment's one spelling: 0x-prefixed lowercase hex. It is
	// RE-DERIVED from WireBytes rather than taken from the signer, so the two
	// columns cannot describe different transactions.
	TxHash string
	// AccountSequence and LastLedgerSequence are the replay fence. Both are
	// pinned into the intent's identity document AND into the typed sidecar,
	// because migration 102's trigger reads the first and a no-send proof needs
	// the second as an integer.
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
	// ProviderID labels the node the initial broadcast attempt will be made
	// through.
	ProviderID string
}

// xrplSignedAttemptEvidence is what the caller must carry into
// PreparedSweepAttempt. Both fields are REQUIRED by
// validInitialBroadcastAttempt, and the Tron lane once computed them here and
// threw them away -- so BroadcastInitial refused every freshly signed sweep
// before making any node call, reported as an invalid broadcast rather than as
// missing evidence.
type xrplSignedAttemptEvidence struct {
	SignedAt               time.Time
	NonceStateID           uuid.UUID
	AllocationFencingToken int64
}

// persistXRPLSignedAttempt writes every durable row one XRPL consolidation
// signature produces, in the order the schema requires.
//
// # The order is not arbitrary
//
// It mirrors the EVM, Tron and Solana paths exactly, because the guards it
// relies on are the same ones and several read rows written earlier in the
// sequence:
//
//  1. evm_account_nonce_states -- taken FOR UPDATE first. That LOCK, not the
//     nonce value, is what serialises two workers signing from one address.
//     Migration 102 widened this table's address CHECK, and it is the FIRST
//     write on the signing path: without that widening an XRPL sweep would have
//     died here, inside the transaction that had already resolved a signing key.
//  2. evm_sweep_nonce_allocations INSERT 'allocated'. The migration-35 trigger
//     assigns nonce and allocation_fencing_token; the writer has no grant on
//     them and must not name them. For an r-address the assigned nonce is NULL,
//     because that trigger discriminates on the address SHAPE -- so XRPL's real
//     sequence lives in the sidecar, exactly as Tron's expiration does.
//  3. evm_sweep_signed_transaction_intents INSERT with protocol='xrpl'.
//     Migration 102's arm requires the allocation to have NO nonce and the
//     identity document to carry account_sequence and last_ledger_sequence, plus
//     a from_address equal to the allocation's address.
//  4. xrpl_sweep_transaction_intents -- the typed sidecar. This is the row a
//     no-send proof reads: without it the exit is unreachable, so an XRPL
//     consolidation that signed could never release its fee hold.
//  5. evm_sweep_nonce_allocations UPDATE 'signed'.
//  6. evm_sweep_broadcast_attempts INSERT 'started'.
//
// No execution status update belongs here. status='signing' was committed by the
// claim, and the reclaim predicate keys off these evidence rows rather than off
// status.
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

	// An XRPL observation carries no PENDING nonce in the EVM sense. Zero is the
	// right value rather than a placeholder: ck_evm_account_nonce_states_next and
	// _observed are NOT NULL and integral with next >= observed, so a chain whose
	// sequence lives elsewhere must still write a number, and zero is the only
	// one that cannot be mistaken for a real cursor. GREATEST() in the upsert then
	// leaves any existing value alone.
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
	// The trigger must NOT have assigned a nonce. If it did, the address it saw
	// was EVM-shaped, which means the allocation and this signature disagree
	// about what chain they are on -- and the signature carries an XRPL sequence
	// that has nothing to do with the burned slot.
	if nonce != nil {
		return xrplSignedAttemptEvidence{}, fmt.Errorf(
			"%w: an XRPL sweep allocation was assigned nonce %d",
			ErrExecutionConflict, *nonce,
		)
	}
	if allocationFence <= 0 {
		return xrplSignedAttemptEvidence{}, ErrExecutionConflict
	}

	// The clock comes from the database, inside this transaction. Both the intent
	// and the sidecar carry a CHECK tying their timestamps to created_at, and
	// created_at defaults to the database's clock -- so a worker's own time.Now()
	// would fail whenever the hosts drifted apart.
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

// insertXRPLSweepIntentSidecar writes the typed protocol record.
//
// This row is the whole reason a no-send proof can exist on this chain. That
// proof compares last_ledger_sequence against a validated ledger index the
// ingested chain has reached, and a BIGINT column is the only form that
// comparison can take -- the same value is present in the intent's
// protocol_identity JSONB, but a predicate over `->> 'last_ledger_sequence'`
// compares text, where '9' sorts after '10'.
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

// marshalXRPLProtocolIdentity renders the identity document migration 102's
// trigger reads.
//
// The trigger requires account_sequence, last_ledger_sequence and a from_address
// equal to the ALLOCATION's address -- so this document is not decoration: it is
// what proves the persisted bytes belong to the lane that allocated them.
//
// The two sequence values are rendered as JSON NUMBERS. The trigger compares
// `->> 'account_sequence'` against the sidecar's `::text`, and PostgreSQL renders
// a JSON number without quotes, so a string here would compare unequal to itself.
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

// validXRPLSigningInput refuses an input that cannot produce a valid row before
// any statement runs, so a failure names the missing value rather than a
// constraint.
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
	// 64 hex characters: an XRPL transaction id is a 32-byte SHA-512Half, the
	// same width as an EVM hash. This is why migration 102 widened no hash CHECK.
	if !matchesPOSIX(`^0x[0-9a-f]{64}$`, signed.TxHash) {
		return fmt.Errorf(
			"%w: XRPL sweep transaction hash %q is not 0x-prefixed 64 hex",
			ErrExecutionSigning, signed.TxHash,
		)
	}
	if len(signed.WireBytes) == 0 {
		return fmt.Errorf("%w: XRPL sweep signed bytes are empty", ErrExecutionSigning)
	}
	// THE BYTES ARE RE-HASHED. This is the cryptographic binding between the two
	// columns: without it, `signed_transaction_bytes` and `tx_hash` are two
	// independent claims, and settlement joins on the second while a rebroadcast
	// sends the first.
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
	// The signer must be the address the execution row names. On XRPL the account
	// that signs is also the account that pays and the account the money leaves,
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

// verifyPersistedXRPLSweep is the replay-side check: it re-derives the
// transaction id from the stored bytes and refuses any disagreement with the row
// or with the lease.
//
// # What it proves and what it does not
//
// It proves the persisted bytes ARE the transaction the row names, because the
// id is a hash of exactly those bytes under XRPL's own prefix. It also proves
// the three copies of the replay fence -- the typed sidecar, the JSONB identity
// and the lease's own source address -- agree, which is how a crash recovery
// avoids terminalising or re-broadcasting the wrong transaction.
//
// ponytail: it does NOT parse the serialization to confirm the amount and the
// destination inside it, the way tronoutbound and solanaoutbound do. A decoder
// exists -- the SDK's binary-codec round-trips these bytes, and the lane's test
// uses it to read the signed amount, destination and account off the wire -- so
// the ceiling is a choice, not an absence: on the REPLAY path the bytes were
// built inside the fenced transaction from locked rows, the id hashes them, and
// nothing rewrites the column, so a decode here would re-check the writer
// against itself. The upgrade, if an issued-currency lane ever writes a
// second Amount shape into this table, is to decode and compare against the
// plan the sidecar names.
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
	// The JSONB document is the third copy, and the one migration 102's trigger
	// read at INSERT. It is checked against the sidecar rather than against the
	// bytes for the reason the ponytail note above gives: if these two ever
	// disagreed, a no-send proof would fire against a window the intent does not
	// have.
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
