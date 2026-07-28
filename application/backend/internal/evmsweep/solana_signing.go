package evmsweep

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"fiatless/internal/solanaoutbound"

	"github.com/google/uuid"

	"gorm.io/gorm"
)

// solanaSweepSerializer names the exact encoder that produced the persisted
// bytes, so a future decoder knows how to read them without knowing which lane
// wrote the row.
const solanaSweepSerializer = "solana-transaction-binary-v1"

// SolanaSigningInput is everything the persistence step needs that it cannot
// derive.
//
// The signed transaction is passed already built. That split is deliberate:
// building requires a node round trip for the blockhash and TWO signer calls,
// and none of those may happen while this transaction holds the nonce cursor and
// the advisory address-lane lock.
type SolanaSigningInput struct {
	Signed solanaoutbound.SignedSweep
	// MaximumFeeLamports is the ceiling the leg was reserved against,
	// denormalised onto the sidecar so an operator can read what was held beside
	// what was signed.
	MaximumFeeLamports int64
	// KeyReference and KeyVersion identify the AUTHORITY's key without revealing
	// it. The treasury's key is not recorded here: the intent's one pair of
	// columns describes the key whose spend this row authorises, and the
	// treasury's participation is already durable as the fee payer address.
	KeyReference string
	KeyVersion   string
	// ProviderID labels the node the initial broadcast attempt will be made
	// through.
	ProviderID string
}

// solanaSignedAttemptEvidence is what the caller must carry into
// PreparedSweepAttempt. Both fields are REQUIRED by validInitialBroadcastAttempt,
// and the Tron lane once computed them here and threw them away — so
// BroadcastInitial refused every freshly signed sweep before making any node
// call, reported as an invalid broadcast rather than as missing evidence.
type solanaSignedAttemptEvidence struct {
	SignedAt               time.Time
	NonceStateID           uuid.UUID
	AllocationFencingToken int64
}

// persistSolanaSignedAttempt writes every durable row one Solana consolidation
// signature produces, in the order the schema requires.
//
// # The order is not arbitrary
//
// It mirrors the EVM and Tron paths exactly, because the guards it relies on are
// the same ones and several read rows written earlier in the sequence:
//
//  1. evm_account_nonce_states — taken FOR UPDATE first. That LOCK, not the
//     nonce value, is what serialises two workers signing from one address, so a
//     nonce-less chain needs it just as much. Migration 86 widened this table's
//     address CHECK, and it is the FIRST write on the signing path: without that
//     widening a Solana sweep would have died here, inside the transaction that
//     had already resolved two signing keys.
//  2. evm_sweep_nonce_allocations INSERT 'allocated'. The migration-35 trigger
//     assigns nonce and allocation_fencing_token; the writer has no grant on
//     them and must not name them. For a base58 address the assigned nonce is
//     NULL, because that trigger discriminates on the address SHAPE.
//  3. evm_sweep_signed_transaction_intents INSERT with protocol='solana'.
//     Migration 86's arm requires the allocation to have NO nonce and the
//     identity document to carry recent_blockhash and last_valid_block_height,
//     plus a from_address equal to the allocation's address — the AUTHORITY,
//     which is the deposit wallet, not the treasury that is paying.
//  4. solana_sweep_transaction_intents — the typed sidecar. This is the row the
//     expired-unsent proof reads: without it the exit is unreachable, so a
//     Solana consolidation that signed could never release its fee hold.
//  5. evm_sweep_nonce_allocations UPDATE 'signed'.
//  6. evm_sweep_broadcast_attempts INSERT 'started'.
//
// No execution status update belongs here. status='signing' was committed by the
// claim, and the reclaim predicate keys off these evidence rows rather than off
// status.
func persistSolanaSignedAttempt(
	tx *gorm.DB,
	ids deterministicExecutionIDs,
	lease PreparationLease,
	execution preparationExecutionRow,
	input SolanaSigningInput,
) (solanaSignedAttemptEvidence, error) {
	if err := validSolanaSigningInput(input, execution); err != nil {
		return solanaSignedAttemptEvidence{}, err
	}

	// A Solana observation carries no pending nonce. Zero is the right value
	// rather than a placeholder: ck_evm_account_nonce_states_next and _observed
	// are NOT NULL and integral with next >= observed, so a nonce-less chain must
	// still write a number, and zero is the only one that cannot be mistaken for
	// a real cursor. GREATEST() in the upsert then leaves any existing value
	// alone.
	observation := PendingNonceObservation{
		PendingNonce:  0,
		BlockchainID:  execution.BlockchainID,
		SourceAddress: execution.SourceAddress,
		ProviderID:    input.ProviderID,
	}

	nonceStateID, err := upsertPreparationNonceState(tx, execution, observation)
	if err != nil {
		return solanaSignedAttemptEvidence{}, err
	}
	nonce, allocationFence, err := insertPreparationNonceAllocation(
		tx, ids, lease, execution, nonceStateID, observation,
	)
	if err != nil {
		return solanaSignedAttemptEvidence{}, err
	}
	// The trigger must NOT have assigned a nonce. If it did, the address it saw
	// was account-model shaped, which means the allocation and this signature
	// disagree about what chain they are on — and the signature carries no nonce
	// to honour the burned slot.
	if nonce != nil {
		return solanaSignedAttemptEvidence{}, fmt.Errorf(
			"%w: a Solana sweep allocation was assigned nonce %d",
			ErrExecutionConflict, *nonce,
		)
	}
	if allocationFence <= 0 {
		return solanaSignedAttemptEvidence{}, ErrExecutionConflict
	}

	// The clock comes from the database, inside this transaction. Both the intent
	// and the sidecar carry a CHECK tying their timestamps to created_at, and
	// created_at defaults to the database's clock — so a worker's own time.Now()
	// would fail whenever the hosts drifted apart.
	signedAt, err := loadPlanningDatabaseTime(tx)
	if err != nil {
		return solanaSignedAttemptEvidence{}, err
	}

	identity, err := marshalSolanaProtocolIdentity(input.Signed)
	if err != nil {
		return solanaSignedAttemptEvidence{}, err
	}
	if err := insertPreparationSignedIntent(tx, ids, lease, signedIntentRow{
		Protocol:         SolanaProfile.Namespace,
		Serializer:       solanaSweepSerializer,
		ProtocolIdentity: identity,
		TxHash:           input.Signed.TxHash(),
		WireBytes:        input.Signed.WireBytes(),
		SHA256:           input.Signed.SHA256(),
		KeyReference:     input.KeyReference,
		KeyVersion:       input.KeyVersion,
		SignedAt:         signedAt,
	}); err != nil {
		return solanaSignedAttemptEvidence{}, err
	}
	if err := insertSolanaSweepIntentSidecar(tx, ids, lease, input); err != nil {
		return solanaSignedAttemptEvidence{}, err
	}
	if err := markPreparationNonceSigned(tx, ids, lease, signedAt); err != nil {
		return solanaSignedAttemptEvidence{}, err
	}
	if err := insertPreparationBroadcastAttempt(
		tx, ids, lease, observation, signedAt,
	); err != nil {
		return solanaSignedAttemptEvidence{}, err
	}
	return solanaSignedAttemptEvidence{
		SignedAt:               signedAt,
		NonceStateID:           nonceStateID,
		AllocationFencingToken: allocationFence,
	}, nil
}

// insertSolanaSweepIntentSidecar writes the typed protocol record.
//
// This row is the whole reason the expired-unsent exit can exist on this chain.
// The exit's no-send proof compares last_valid_block_height against a block
// height the cluster reported, and a BIGINT column is the only form that
// comparison can take — the same value is present in the intent's
// protocol_identity JSONB, but a predicate over `->> 'last_valid_block_height'`
// compares text, where '9' sorts after '10'.
//
// Every value comes from the SIGNED transaction's own accessors, never from the
// caller's idea of what it signed, so the sidecar cannot describe different bytes
// than the ones persisted alongside it.
func insertSolanaSweepIntentSidecar(
	tx *gorm.DB,
	ids deterministicExecutionIDs,
	lease PreparationLease,
	input SolanaSigningInput,
) error {
	identity := input.Signed.ProtocolIdentity()
	blockhash, _ := identity["recent_blockhash"].(string)
	feePayer, _ := identity["fee_payer"].(string)
	horizon, _ := identity["last_valid_block_height"].(uint64)
	if blockhash == "" || feePayer == "" || horizon == 0 {
		return fmt.Errorf(
			"%w: the signed Solana consolidation carries no usable replay fence",
			ErrExecutionSigning,
		)
	}
	result := tx.Exec(`
		INSERT INTO solana_sweep_transaction_intents (
			signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id,
			recent_blockhash, last_valid_block_height, fee_payer_address,
			transaction_hash, maximum_fee_lamports
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, ids.SignedIntentID, lease.ExecutionID, lease.BlockchainID,
		blockhash, int64(horizon), feePayer,
		input.Signed.TxHash(), input.MaximumFeeLamports)
	if result.Error != nil {
		return fmt.Errorf("insert Solana sweep intent sidecar: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrExecutionConflict
	}
	return nil
}

// marshalSolanaProtocolIdentity renders the identity document migration 86's
// trigger reads.
//
// The map comes from the builder, which assembles it from the transaction it
// produced. The trigger requires recent_blockhash, last_valid_block_height and a
// from_address equal to the ALLOCATION's address — so this document is not
// decoration: it is what proves the persisted bytes belong to the lane that
// allocated them.
func marshalSolanaProtocolIdentity(
	signed solanaoutbound.SignedSweep,
) ([]byte, error) {
	identity := signed.ProtocolIdentity()
	if err := requireSolanaIdentityKeys(identity); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return nil, ErrExecutionSigning
	}
	return encoded, nil
}

// requireSolanaIdentityKeys refuses a document the migration-86 trigger would.
//
// A present-but-nil value is as useless as an absent key: the trigger tests
// `protocol_identity ->> 'x' IS NULL`, which a JSON null satisfies. Checking
// here matters because by trigger time the allocation row is already written, so
// the whole transaction rolls back and the worker retries into the same wall.
func requireSolanaIdentityKeys(identity map[string]any) error {
	for _, required := range []string{
		"from_address", "fee_payer", "recent_blockhash", "last_valid_block_height",
	} {
		value, present := identity[required]
		if !present || value == nil {
			return fmt.Errorf(
				"%w: Solana protocol identity is missing %s",
				ErrExecutionSigning, required,
			)
		}
	}
	return nil
}

// validSolanaSigningInput refuses an input that cannot produce a valid row
// before any statement runs, so a failure names the missing value rather than a
// constraint.
func validSolanaSigningInput(
	input SolanaSigningInput,
	execution preparationExecutionRow,
) error {
	if input.KeyReference == "" || input.KeyVersion == "" {
		return errors.New("Solana sweep signing requires a key reference and version")
	}
	if !validObservationProvider(input.ProviderID) {
		return errors.New("Solana sweep signing requires a valid provider id")
	}
	// 128 hex characters, not 64: a Solana transaction is identified by its FIRST
	// SIGNATURE, which is 64 bytes. Migration 86 widened exactly three tx_hash
	// CHECKs for this and deliberately left every BLOCK hash at 64.
	if !matchesPOSIX(`^0x[0-9a-f]{128}$`, input.Signed.TxHash()) {
		return fmt.Errorf(
			"%w: Solana sweep transaction hash %q is not 0x-prefixed 128 hex",
			ErrExecutionSigning, input.Signed.TxHash(),
		)
	}
	if len(input.Signed.WireBytes()) == 0 {
		return fmt.Errorf("%w: Solana sweep signed bytes are empty", ErrExecutionSigning)
	}
	if input.MaximumFeeLamports <= 0 {
		return fmt.Errorf(
			"%w: a Solana consolidation must record the ceiling it was held against",
			ErrExecutionSigning,
		)
	}
	// The AUTHORITY must be the address the execution row names, and the fee
	// payer must be its destination. Both are read back out of the signed bytes
	// rather than off the request, which is the only reading that cannot have
	// drifted from what the two keys actually signed.
	verified, err := verifySolanaSweepBytes(input.Signed, execution)
	if err != nil {
		return err
	}
	if !SolanaProfile.canonicalStoredAddress(verified.Source) ||
		!SolanaProfile.canonicalStoredAddress(verified.FeePayer) {
		return fmt.Errorf(
			"%w: a Solana consolidation named a non-canonical account",
			ErrCustodyIdentity,
		)
	}
	return nil
}

// verifySolanaSweepBytes parses a freshly built consolidation back and checks it
// against the execution row it belongs to.
func verifySolanaSweepBytes(
	signed solanaoutbound.SignedSweep,
	execution preparationExecutionRow,
) (solanaoutbound.VerifiedSweep, error) {
	verified, err := solanaoutbound.VerifyPersistedSweep(
		solanaoutbound.PersistedSweepEvidence{
			WireBytes:            signed.WireBytes(),
			TxHash:               signed.TxHash(),
			SHA256:               signed.SHA256(),
			Source:               execution.SourceAddress,
			FeePayer:             execution.DestinationAddress,
			LastValidBlockHeight: solanaHorizonOf(signed),
		},
	)
	if err != nil {
		return solanaoutbound.VerifiedSweep{}, fmt.Errorf(
			"%w: %v", ErrCustodyIdentity, err,
		)
	}
	return verified, nil
}

// solanaHorizonOf reads the blockhash horizon out of the identity document.
func solanaHorizonOf(signed solanaoutbound.SignedSweep) uint64 {
	horizon, _ := signed.ProtocolIdentity()["last_valid_block_height"].(uint64)
	return horizon
}

// verifyPersistedSolanaSweep is the replay-side check: it re-derives the
// consolidation from the stored bytes and refuses any disagreement with the row
// or with the lease.
//
// It is separate from verifySolanaSweepBytes because the two have different
// inputs — this one has only columns — and because the replay path must also
// prove the sidecar and the JSONB identity agree with the bytes. All three are
// copies of the same facts, and a disagreement between them is exactly how a
// crash recovery ends up broadcasting or terminalising the wrong transaction.
func verifyPersistedSolanaSweep(
	wire []byte,
	txHash string,
	digest [sha256.Size]byte,
	identity map[string]any,
	expectedSource string,
	feePayer string,
	blockhash string,
	horizon uint64,
) error {
	if _, err := solanaoutbound.VerifyPersistedSweep(
		solanaoutbound.PersistedSweepEvidence{
			WireBytes:            wire,
			TxHash:               txHash,
			SHA256:               digest,
			Source:               expectedSource,
			FeePayer:             feePayer,
			Blockhash:            blockhash,
			LastValidBlockHeight: horizon,
		},
	); err != nil {
		return fmt.Errorf(
			"%w: persisted Solana sweep bytes did not verify: %v",
			ErrExecutionConflict, err,
		)
	}
	// The JSONB document is the third copy, and the one the migration-86 trigger
	// read at INSERT. It is checked against the sidecar rather than against the
	// bytes because the horizon is not IN the bytes: if these two ever disagreed,
	// the expired-unsent exit would fire against a window the intent does not
	// have.
	if documentString(identity, "from_address") != expectedSource ||
		documentString(identity, "fee_payer") != feePayer ||
		documentString(identity, "recent_blockhash") != blockhash ||
		documentUint64(identity, "last_valid_block_height") != horizon {
		return fmt.Errorf(
			"%w: the Solana sidecar disagrees with the signed intent's identity",
			ErrExecutionConflict,
		)
	}
	return nil
}

func documentString(identity map[string]any, key string) string {
	value, _ := identity[key].(string)
	return value
}

// documentUint64 reads a number back out of a decoded JSON document.
//
// encoding/json decodes every number into float64, so the value that went in as
// a uint64 comes back as a float — and a float64 carries 53 bits of mantissa. A
// block height is far below that today, and the conversion is written once here
// rather than inline so that the day it is not, there is one place to fix.
func documentUint64(identity map[string]any, key string) uint64 {
	switch value := identity[key].(type) {
	case float64:
		if value < 0 {
			return 0
		}
		return uint64(value)
	case uint64:
		return value
	default:
		return 0
	}
}
