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

// solanaSweepSerializer names the encoder that produced the persisted bytes.
const solanaSweepSerializer = "solana-transaction-binary-v1"

// SolanaSigningInput is everything the persistence step needs that it cannot
// derive. The transaction arrives already built: building needs a node round
// trip and two signer calls, none of which may happen while this transaction
// holds the nonce cursor and the address-lane lock.
type SolanaSigningInput struct {
	Signed solanaoutbound.SignedSweep
	// MaximumFeeLamports is the ceiling the leg was reserved against, recorded
	// on the sidecar.
	MaximumFeeLamports int64
	// KeyReference and KeyVersion identify the authority's key without
	// revealing it; the treasury's participation is durable as fee_payer_address.
	KeyReference string
	KeyVersion   string
	// ProviderID labels the node the initial broadcast attempt goes through.
	ProviderID string
}

// solanaSignedAttemptEvidence is what the caller must carry into
// PreparedSweepAttempt; validInitialBroadcastAttempt requires both ids.
type solanaSignedAttemptEvidence struct {
	SignedAt               time.Time
	NonceStateID           uuid.UUID
	AllocationFencingToken int64
}

// persistSolanaSignedAttempt writes every durable row one Solana consolidation
// signature produces, in the order the schema's guards read them: the nonce
// state FOR UPDATE (the lock, not the nonce, serialises two workers on one
// address), the allocation 'allocated' (the trigger assigns a NULL nonce for a
// base58 address), the intent with protocol='solana', the
// solana_sweep_transaction_intents sidecar, the allocation 'signed', and the
// broadcast attempt 'started'. No execution status is written here: the claim
// committed 'signing', and the reclaim predicate keys off these evidence rows.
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

	// No pending nonce: zero satisfies ck_evm_account_nonce_states_next and
	// _observed, and GREATEST() in the upsert leaves an existing value alone.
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
	// A nonce here means the trigger saw an account-model address: the
	// allocation and this signature disagree about which chain they are on.
	if nonce != nil {
		return solanaSignedAttemptEvidence{}, fmt.Errorf(
			"%w: a Solana sweep allocation was assigned nonce %d",
			ErrExecutionConflict, *nonce,
		)
	}
	if allocationFence <= 0 {
		return solanaSignedAttemptEvidence{}, ErrExecutionConflict
	}

	// Database clock: the intent and the sidecar both CHECK their timestamps
	// against created_at, which defaults to the database's clock.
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

// insertSolanaSweepIntentSidecar writes the typed protocol record. The BIGINT
// last_valid_block_height is the only form a no-send proof could compare; the
// same value in protocol_identity JSONB compares as text. Every value comes
// from the signed transaction's own accessors, never from the caller.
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

// marshalSolanaProtocolIdentity renders the identity document
// validate_new_evm_sweep_signed_intent reads: recent_blockhash,
// last_valid_block_height and a from_address equal to the allocation's.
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

// requireSolanaIdentityKeys refuses a document the intent trigger would. A
// JSON null satisfies its `->> 'x' IS NULL` test, and by trigger time the
// allocation row is already written.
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
// before any statement runs, so a failure names the value, not a constraint.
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
	// 128 hex, not 64: a Solana transaction is identified by its first
	// signature, which is 64 bytes.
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
	// Authority and fee payer are read back out of the signed bytes, not off
	// the request.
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
// consolidation from the stored bytes and refuses any disagreement with the
// row or the lease. The sidecar and the JSONB identity are two more copies of
// the same facts, and a disagreement is how a crash recovery broadcasts or
// terminalises the wrong transaction.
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
	// The JSONB document is checked against the sidecar rather than the bytes
	// because the horizon is not in the bytes.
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

// documentUint64 reads a number back out of a decoded JSON document, where
// encoding/json has made it a float64 (53-bit mantissa; a block height is far
// below that).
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
