package evmsweep

import (
	"encoding/json"
	"errors"
	"fiatless/pkg/chainhash"
	"fmt"

	"fiatless/internal/tronoutbound"

	"gorm.io/gorm"
)

const tronSweepSerializer = "tron-protobuf-raw-v1"

// Built before persistence: no node call or signing may happen while the lane lock is held.
type TronSigningInput struct {
	Signed       tronoutbound.SignedTransaction
	KeyReference string
	KeyVersion   string
	ProviderID   string
}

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

// The expiry proof needs this typed TIMESTAMPTZ: JSONB expiration_ms would compare as text.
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
	// Tron hashes are bare lowercase hex (no 0x), the same rule as the database CHECK.
	if !chainhash.ValidTransaction(chainhash.Tron, input.Signed.TxHash()) {
		return fmt.Errorf(
			"%w: Tron sweep transaction hash %q is not a canonical Tron transaction id",
			ErrExecutionSigning, input.Signed.TxHash(),
		)
	}
	if len(input.Signed.WireBytes()) == 0 {
		return fmt.Errorf("%w: Tron sweep signed bytes are empty", ErrExecutionSigning)
	}
	// `from` is derived from the signer, so this proves the resolved key belongs to this item.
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
	if !parameters.Expiration.After(parameters.TransactionTimestamp) {
		return fmt.Errorf(
			"%w: Tron sweep expiration %s is not after its timestamp %s",
			ErrExecutionSigning, parameters.Expiration, parameters.TransactionTimestamp,
		)
	}
	return nil
}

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
