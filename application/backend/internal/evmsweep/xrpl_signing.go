package evmsweep

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"fiatless/internal/xrploutbound"

	"gorm.io/gorm"
)

const xrplSweepSerializer = "xrpl-binary-v1"

type XRPLSignedSweep struct {
	WireBytes          []byte
	TxHash             string
	AccountSequence    uint32
	LastLedgerSequence uint32
	SignedAtLedger     uint32
	FeeDrops           int64
	SourceAddress      string
}

func (signed XRPLSignedSweep) sha256Digest() [sha256.Size]byte {
	return sha256.Sum256(signed.WireBytes)
}

type XRPLSigningInput struct {
	Signed       XRPLSignedSweep
	KeyReference string
	KeyVersion   string
	ProviderID   string
}

// XRPL's nonce allocation is NULL; the real account sequence lives in the sidecar.
func persistXRPLSignedAttempt(
	tx *gorm.DB,
	ids deterministicExecutionIDs,
	lease PreparationLease,
	execution preparationExecutionRow,
	input XRPLSigningInput,
) (referenceSignedAttemptEvidence, error) {
	if err := validXRPLSigningInput(input, execution); err != nil {
		return referenceSignedAttemptEvidence{}, err
	}
	identity, err := marshalXRPLProtocolIdentity(input.Signed)
	if err != nil {
		return referenceSignedAttemptEvidence{}, err
	}
	return persistReferenceSignedAttempt(tx, ids, lease, execution,
		referenceSignedAttempt{
			family:     "an XRPL",
			providerID: input.ProviderID,
			intent: signedIntentRow{
				Protocol:         XRPLProfile.Namespace,
				Serializer:       xrplSweepSerializer,
				ProtocolIdentity: identity,
				TxHash:           input.Signed.TxHash,
				WireBytes:        input.Signed.WireBytes,
				SHA256:           input.Signed.sha256Digest(),
				KeyReference:     input.KeyReference,
				KeyVersion:       input.KeyVersion,
			},
			sidecar: func(tx *gorm.DB) error {
				return insertXRPLSweepIntentSidecar(tx, ids, lease, input.Signed)
			},
		})
}

// The no-send proof needs a BIGINT: the JSONB copy compares as text, where '9' sorts after '10'.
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
	return requireOneRow(
		result, "insert XRPL sweep intent sidecar", ErrExecutionConflict,
	)
}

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
	if !matchesPOSIX(`^0x[0-9a-f]{64}$`, signed.TxHash) {
		return fmt.Errorf(
			"%w: XRPL sweep transaction hash %q is not 0x-prefixed 64 hex",
			ErrExecutionSigning, signed.TxHash,
		)
	}
	if len(signed.WireBytes) == 0 {
		return fmt.Errorf("%w: XRPL sweep signed bytes are empty", ErrExecutionSigning)
	}
	// Re-hashed: otherwise settlement could join on one hash while a rebroadcast sends other bytes.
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
	// On XRPL the signer is also the fee payer and the source, so one comparison covers all three.
	if !XRPLProfile.canonicalStoredAddress(signed.SourceAddress) ||
		signed.SourceAddress != execution.SourceAddress {
		return fmt.Errorf(
			"%w: an XRPL consolidation signed as %q but the execution names %q",
			ErrCustodyIdentity, signed.SourceAddress, execution.SourceAddress,
		)
	}
	return nil
}

// Does not decode amount and destination (Tron and Solana do); add that before any issued-currency lane.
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
	// Checked against the sidecar: if they disagreed, a no-send proof would fire on the wrong window.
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
