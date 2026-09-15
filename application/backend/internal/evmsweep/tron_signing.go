package evmsweep

import (
	"encoding/json"
	"errors"
	"fiatless/pkg/chainhash"
	"fmt"

	"fiatless/internal/tronoutbound"

	"gorm.io/gorm"
)

// tronSweepSerializer names the encoder that produced the persisted bytes; it
// is the withdrawal lane's value, because both use the same protobuf marshal.
const tronSweepSerializer = "tron-protobuf-raw-v1"

// TronSigningInput is everything the persistence step needs that it cannot
// derive. The transaction arrives already built: building needs a node round
// trip and a signer call, neither of which may happen while this transaction
// holds the nonce cursor and the address-lane lock.
type TronSigningInput struct {
	Signed tronoutbound.SignedTransaction
	// KeyReference and KeyVersion identify the key without revealing it.
	KeyReference string
	KeyVersion   string
	// ProviderID labels the node the initial broadcast attempt goes through.
	ProviderID string
}

// persistTronSignedAttempt validates the signing input, marshals the protocol
// identity the 'tron' insert trigger requires (ref_block_number, expiration_ms
// and from_address), and hands the rest to persistReferenceSignedAttempt. The
// sidecar is tron_sweep_transaction_intents, which is what the expired_unsent
// proof reads.
func persistTronSignedAttempt(
	tx *gorm.DB,
	ids deterministicExecutionIDs,
	lease PreparationLease,
	execution preparationExecutionRow,
	input TronSigningInput,
) (referenceSignedAttemptEvidence, error) {
	if err := validTronSigningInput(input, execution); err != nil {
		return referenceSignedAttemptEvidence{}, err
	}
	identity, err := marshalTronProtocolIdentity(input.Signed)
	if err != nil {
		return referenceSignedAttemptEvidence{}, err
	}
	return persistReferenceSignedAttempt(tx, ids, lease, execution,
		referenceSignedAttempt{
			family:     "a Tron",
			providerID: input.ProviderID,
			intent: signedIntentRow{
				Protocol:         TronProfile.Namespace,
				Serializer:       tronSweepSerializer,
				ProtocolIdentity: identity,
				TxHash:           input.Signed.TxHash(),
				WireBytes:        input.Signed.WireBytes(),
				SHA256:           input.Signed.SHA256(),
				KeyReference:     input.KeyReference,
				KeyVersion:       input.KeyVersion,
			},
			sidecar: func(tx *gorm.DB) error {
				return insertTronSweepIntentSidecar(tx, ids, lease, input.Signed)
			},
		})
}

// insertTronSweepIntentSidecar writes the typed protocol record the
// expired_unsent proof reads: a TIMESTAMPTZ expiration is the only form
// protect_evm_sweep_leg_execution can compare against clock_timestamp(); the
// JSONB expiration_ms compares as text. Every value comes from Parameters(),
// which the builder returned from the transaction it produced, and the
// sidecar's insert trigger proves the hash matches the intent's.
func insertTronSweepIntentSidecar(
	tx *gorm.DB,
	ids deterministicExecutionIDs,
	lease PreparationLease,
	signed tronoutbound.SignedTransaction,
) error {
	parameters := signed.Parameters()
	// Parameters() does not deep-copy the reference block slices.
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
	return requireOneRow(
		result, "insert Tron sweep intent sidecar", ErrExecutionConflict,
	)
}

// marshalTronProtocolIdentity renders the identity document
// validate_new_evm_sweep_signed_intent reads: ref_block_number, expiration_ms
// and a from_address (recovered from the signature) equal to the allocation's.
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
// any statement runs, so a failure names the value, not a constraint.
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
	// pkg/chainhash decides Tron's spelling (bare lowercase hex, the way Tron
	// itself writes it) and migration 18's CHECK is built from the same rule,
	// so this refuses exactly what the database would.
	if !chainhash.ValidTransaction(chainhash.Tron, input.Signed.TxHash()) {
		return fmt.Errorf(
			"%w: Tron sweep transaction hash %q is not a canonical Tron transaction id",
			ErrExecutionSigning, input.Signed.TxHash(),
		)
	}
	if len(input.Signed.WireBytes()) == 0 {
		return fmt.Errorf("%w: Tron sweep signed bytes are empty", ErrExecutionSigning)
	}
	// The builder derives `from` from the signer, so this checks the resolved
	// key belongs to this item.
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
	// A closed window would persist evidence of a send that cannot happen.
	if !parameters.Expiration.After(parameters.TransactionTimestamp) {
		return fmt.Errorf(
			"%w: Tron sweep expiration %s is not after its timestamp %s",
			ErrExecutionSigning, parameters.Expiration, parameters.TransactionTimestamp,
		)
	}
	return nil
}

// requireTronIdentityKeys refuses a document the intent trigger would. A JSON
// null satisfies its `->> 'x' IS NULL` test, and by trigger time the allocation
// row is already written.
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
