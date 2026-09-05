package evmsweep

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"

	"fiatless/internal/models"
)

// xrplDropsFeeMode is the fee_mode every XRPL sweep plan records.
const xrplDropsFeeMode = models.EVMSweepFeeMode("xrpl_drops")

// xrplSweepFeePolicy is the fee_policy every XRPL sweep plan records. The
// schema requires a speed, and XRPL has none for a consolidation: a fixed cap
// is offered, so the literal is named once.
const xrplSweepFeePolicy = "normal"

// xrplMaxFeeDrops (one XRP) bounds the configured consolidation fee: a
// misconfigured offer would quote a ceiling that dwarfs most deposits and
// take a hold to match.
const xrplMaxFeeDrops = int64(1_000_000)

// xrplFeePolicyVersion names the shape of the fee rule, not its inputs. Bump
// it when the way a ceiling is derived changes; the offered fee is already in
// the digest.
const xrplFeePolicyVersion = "xrpl-sweep-fee-v1"

// XRPLFeePolicyDigest is the fee policy digest an XRPL plan pins. It is
// derived from the offered fee, so plans quoted under different offers are
// correctly non-comparable.
func XRPLFeePolicyDigest(feeDrops int64) string {
	sum := sha256.Sum256([]byte(xrplFeePolicyDigestInput(feeDrops)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// xrplFeePolicyDigestInput is the canonical string the digest hashes.
func xrplFeePolicyDigestInput(feeDrops int64) string {
	return fmt.Sprintf(
		"%s:fee_drops=%d:paid_by=source:reserve_retained=true",
		xrplFeePolicyVersion, feeDrops,
	)
}

// xrplMaximumFeeDrops validates the offered fee and returns it as the plan's
// ceiling. There is no arithmetic: a Payment offers one number and the ledger
// burns at most that. The bounds are applied at network construction and
// again at each quote.
func xrplMaximumFeeDrops(feeDrops int64) (int64, error) {
	if feeDrops <= 0 {
		return 0, fmt.Errorf(
			"an XRPL consolidation fee of %d drops is not usable: a zero or negative "+
				"fee would quote a consolidation as costing nothing", feeDrops,
		)
	}
	if feeDrops > xrplMaxFeeDrops {
		return 0, fmt.Errorf(
			"an XRPL consolidation fee of %d drops exceeds the %d drop ceiling this lane accepts",
			feeDrops, xrplMaxFeeDrops,
		)
	}
	return feeDrops, nil
}

// xrplRetainDrops is what an XRPL consolidation must leave behind: the
// policy's retain plus the account reserve (base + owner_count * increment).
// Sweeping below the reserve strands the trust lines future deposits need and
// fails with tecINSUFFICIENT_RESERVE after burning the fee, on every retry.
// Folding the reserve into retain makes ck_evm_sweep_native_plans_outcome
// (balance_ceiling = retain + maximum_fee + amount) the reserve rule, and
// enforce_xrpl_sweep_native_plan_reserve proves the retain covers the recorded
// reserve. The two are added, not maximised: they mean different things.
func xrplRetainDrops(policyRetain *big.Int, reserveDrops int64) (*big.Int, error) {
	if policyRetain == nil || policyRetain.Sign() < 0 {
		return nil, fmt.Errorf(
			"%w: an XRPL consolidation needs a non-negative policy retain amount",
			ErrPolicyUnavailable,
		)
	}
	if reserveDrops <= 0 {
		// Zero is not "no reserve": every XRPL account owes at least the base
		// reserve, so zero means it was never observed.
		return nil, fmt.Errorf(
			"%w: an XRPL consolidation needs an observed account reserve, got %d drops",
			ErrXRPLReserveUnobserved, reserveDrops,
		)
	}
	return new(big.Int).Add(new(big.Int).Set(policyRetain), big.NewInt(reserveDrops)), nil
}
