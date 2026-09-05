package evmsweep

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"

	"fiatless/internal/models"
)

// solanaLamportsFeeMode is the fee_mode every Solana plan and leg records.
const solanaLamportsFeeMode = models.EVMSweepFeeMode("solana_lamports")

// solanaSweepFeePolicy is the fee_policy every Solana plan and leg records.
// The schema requires slow/normal/fast; Solana v1 sets no compute-unit price,
// so there is no speed to choose, and one constant keeps the native and token
// planners on the same literal.
const solanaSweepFeePolicy = "normal"

// solanaConsolidationSignatures is how many base fees a consolidation pays:
// the treasury signs as fee payer and the deposit wallet as authority.
// BuildSignedSweep asserts the same count against the message it builds.
const solanaConsolidationSignatures = int64(2)

// solanaMaxLamportsPerSignature bounds the configured base fee. The cluster's
// has been 5000 lamports for its whole life; a misconfiguration quoting one SOL
// per signature would take a hold that dwarfs most deposits.
const solanaMaxLamportsPerSignature = int64(1_000_000)

// solanaFeePolicyVersion names the shape of the derivation, not its inputs:
// bump it when the way a ceiling is derived changes. The signature count and
// the per-signature price are already inside the digest.
const solanaFeePolicyVersion = "solana-sweep-fee-v1"

// SolanaFeePolicyDigest is the fee policy digest a Solana plan pins. It is
// derived from the inputs, so a changed per-signature price makes plans quoted
// before and after correctly non-comparable.
func SolanaFeePolicyDigest(lamportsPerSignature int64) string {
	sum := sha256.Sum256([]byte(solanaFeePolicyDigestInput(
		lamportsPerSignature, solanaConsolidationSignatures,
	)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// solanaFeePolicyDigestInput is the canonical string the digest hashes.
func solanaFeePolicyDigestInput(lamportsPerSignature, signatures int64) string {
	return fmt.Sprintf(
		"%s:lamports_per_signature=%d:signatures=%d"+
			":priority_fee=0:rent_paid_by_treasury=true",
		solanaFeePolicyVersion, lamportsPerSignature, signatures,
	)
}

// SolanaFeeRequirement is what a consolidation will cost the treasury.
type SolanaFeeRequirement struct {
	// LamportsPerSignature is the cluster's base fee.
	LamportsPerSignature int64
	// AccountRentLamports is the rent-exempt minimum for the treasury's
	// associated token account, zero when it already exists. It is separate
	// from the fee because a reorged rent payment is compensated as rent.
	AccountRentLamports int64
}

// solanaMaximumFeeLamports computes the fee ceiling in lamports. The deposit
// balance is not an input: the treasury is the fee payer, so the ceiling bounds
// what the treasury spends and the deposit address gives up its whole balance
// (ck_evm_sweep_native_plans_outcome: balance_ceiling = retain + amount on this
// fee mode). Subtracting the fee here would strand it in every address forever.
func solanaMaximumFeeLamports(requirement SolanaFeeRequirement) (int64, error) {
	if requirement.LamportsPerSignature <= 0 ||
		requirement.LamportsPerSignature > solanaMaxLamportsPerSignature {
		return 0, fmt.Errorf(
			"Solana base fee of %d lamports per signature is not usable",
			requirement.LamportsPerSignature,
		)
	}
	if requirement.AccountRentLamports < 0 {
		return 0, fmt.Errorf(
			"Solana account rent cannot be negative, got %d",
			requirement.AccountRentLamports,
		)
	}
	if requirement.LamportsPerSignature > math.MaxInt64/solanaConsolidationSignatures {
		return 0, errors.New("Solana fee ceiling overflows int64")
	}
	total := requirement.LamportsPerSignature * solanaConsolidationSignatures
	if total > math.MaxInt64-requirement.AccountRentLamports {
		return 0, errors.New("Solana fee ceiling overflows int64")
	}
	total += requirement.AccountRentLamports
	// The solana_lamports fee-shape arm requires maximum_fee_atomic > 0.
	if total <= 0 {
		return 0, errors.New("Solana fee ceiling computed as zero")
	}
	return total, nil
}
