package evmsweep

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"fiatless/internal/solanaoutbound"

	"gorm.io/gorm"
)

const solanaSweepSerializer = "solana-transaction-binary-v1"

// Built before persistence: no node call or signing may happen while the lane lock is held.
type SolanaSigningInput struct {
	Signed             solanaoutbound.SignedSweep
	MaximumFeeLamports int64
	KeyReference       string
	KeyVersion         string
	ProviderID         string
}

func persistSolanaSignedAttempt(
	tx *gorm.DB,
	ids deterministicExecutionIDs,
	lease PreparationLease,
	execution preparationExecutionRow,
	input SolanaSigningInput,
) (referenceSignedAttemptEvidence, error) {
	if err := validSolanaSigningInput(input, execution); err != nil {
		return referenceSignedAttemptEvidence{}, err
	}
	identity, err := marshalSolanaProtocolIdentity(input.Signed)
	if err != nil {
		return referenceSignedAttemptEvidence{}, err
	}
	return persistReferenceSignedAttempt(tx, ids, lease, execution,
		referenceSignedAttempt{
			family:     "a Solana",
			providerID: input.ProviderID,
			intent: signedIntentRow{
				Protocol:         SolanaProfile.Namespace,
				Serializer:       solanaSweepSerializer,
				ProtocolIdentity: identity,
				TxHash:           input.Signed.TxHash(),
				WireBytes:        input.Signed.WireBytes(),
				SHA256:           input.Signed.SHA256(),
				KeyReference:     input.KeyReference,
				KeyVersion:       input.KeyVersion,
			},
			sidecar: func(tx *gorm.DB) error {
				return insertSolanaSweepIntentSidecar(tx, ids, lease, input)
			},
		})
}

// Typed BIGINT horizon for the no-send proof: the JSONB copy compares as text.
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
	return requireOneRow(
		result, "insert Solana sweep intent sidecar", ErrExecutionConflict,
	)
}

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
	// 128 hex, not 64: a Solana transaction is identified by its 64-byte first signature.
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
	// Authority and fee payer are read back out of the signed bytes, not off the request.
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

func solanaHorizonOf(signed solanaoutbound.SignedSweep) uint64 {
	horizon, _ := signed.ProtocolIdentity()["last_valid_block_height"].(uint64)
	return horizon
}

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
	// Checked against the sidecar, not the bytes: the horizon is not in the bytes.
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

// encoding/json decodes numbers as float64: exact below 2^53, far above any height or sequence.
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
