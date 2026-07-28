package evmsweep

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"

	"fiatless/internal/models"
)

// solanaLamportsFeeMode is the fee_mode migration 86 added for this family.
//
// It is declared here rather than in internal/models for a scope reason and a
// safety one: the constant belongs to the lane that writes it, and a typed
// alias next to its own arithmetic cannot be picked up by an EVM path that has
// no lamport dimension.
const solanaLamportsFeeMode = models.EVMSweepFeeMode("solana_lamports")

// solanaSweepFeePolicy is the fee_policy every Solana sweep plan and leg
// records.
//
// The schema requires one of 'slow', 'normal', 'fast' — a speed dimension that
// exists because an EVM sender chooses a gas price. Solana v1 sets no
// compute-unit price, so every consolidation pays the same base fee and there is
// no speed to choose. The constant is named once for the same reason Tron's is:
// two planners drifting to different literals would make a native and a token
// plan on one chain claim to have been quoted under different policies.
const solanaSweepFeePolicy = "normal"

// solanaConsolidationSignatures is how many signatures a consolidation carries,
// and therefore how many base fees it pays.
//
// TWO, and that is the whole shape of this chain's consolidation: the treasury
// signs as FEE PAYER and the deposit wallet signs as AUTHORITY, in one atomic
// transaction. BuildSignedSweep asserts the same number against the message it
// actually produced, so a third required signature fails at the builder rather
// than as a fee that was quoted for a transaction nobody could sign.
const solanaConsolidationSignatures = int64(2)

// solanaMaxLamportsPerSignature bounds what this lane accepts as a base fee.
//
// The cluster's base fee has been 5000 lamports for its whole life and is a
// governance-settable parameter, so it is configured rather than compiled in —
// but a configuration that said one SOL per signature would quote a ceiling that
// dwarfs most deposits and take a hold to match. Refusing is safer than
// reserving it.
const solanaMaxLamportsPerSignature = int64(1_000_000)

// solanaFeePolicyVersion names the SHAPE of the rule below, not its inputs.
//
// Bump it when the WAY a Solana fee ceiling is derived changes — a priority fee
// dimension, a different rent rule. The signature count and the per-signature
// price are already inside the digest, so changing one of those does not need a
// bump.
const solanaFeePolicyVersion = "solana-sweep-fee-v1"

// SolanaFeePolicyDigest is the value a Solana plan pins as its fee policy
// digest.
//
// A plan records the digest of the policy it was quoted under so a later reader
// can tell whether two plans are comparable. It is DERIVED from the inputs
// rather than configured, exactly as Tron's is: a hand-set digest would stay
// constant while the per-signature price changed underneath it, and plans quoted
// under the old and the new rule would claim to share a policy.
func SolanaFeePolicyDigest(lamportsPerSignature int64) string {
	sum := sha256.Sum256([]byte(solanaFeePolicyDigestInput(
		lamportsPerSignature, solanaConsolidationSignatures,
	)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// solanaFeePolicyDigestInput is the canonical string the digest hashes. It is a
// named function so a test can prove the digest actually depends on the fee
// inputs, rather than re-deriving the format string and proving nothing.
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
	// AccountRentLamports is the rent-exempt minimum for the TREASURY's
	// associated token account, and zero when that account already exists.
	//
	// It is a separate field rather than folded into the base fee because it is a
	// separate PURPOSE: migration 62 made account_rent first-class in the reorg
	// model, and a rent payment that reorged out has to be compensated as rent,
	// not as a fee. Folding the two would make the compensation unattributable.
	AccountRentLamports int64
}

// solanaMaximumFeeLamports computes the fee ceiling in lamports.
//
// # Why the deposit address's balance is not an input
//
// On EVM and Tron the fee comes out of the balance being swept, so the ceiling
// and the amount are two halves of one subtraction. On Solana the FEE PAYER is
// named separately by the transaction, and on a consolidation it is the
// treasury — so the ceiling bounds what the TREASURY spends and the deposit
// address gives up its whole balance. Migration 86's outcome CHECK encodes
// exactly that: `balance_ceiling = retain + amount` on this fee mode, with no
// maximum_fee term.
//
// Getting that backwards is not merely inaccurate. Subtracting the fee would
// strand exactly `maximum_fee` lamports in every deposit address on every sweep,
// forever, because collecting the dust would again have to leave the same amount
// behind.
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
	// A zero ceiling would mean a plan claiming a consolidation costs nothing,
	// and migration 86's solana_lamports arm refuses `maximum_fee_atomic > 0`
	// nowhere else.
	if total <= 0 {
		return 0, errors.New("Solana fee ceiling computed as zero")
	}
	return total, nil
}
