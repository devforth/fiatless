package evmsweep

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"

	"fiatless/internal/models"
)

const xrplDropsFeeMode = models.EVMSweepFeeMode("xrpl_drops")

const xrplSweepFeePolicy = "normal"

const xrplMaxFeeDrops = int64(1_000_000)

// Bump when the ceiling derivation changes; the offered fee is already in the digest.
const xrplFeePolicyVersion = "xrpl-sweep-fee-v1"

func XRPLFeePolicyDigest(feeDrops int64) string {
	sum := sha256.Sum256([]byte(xrplFeePolicyDigestInput(feeDrops)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func xrplFeePolicyDigestInput(feeDrops int64) string {
	return fmt.Sprintf(
		"%s:fee_drops=%d:paid_by=source:reserve_retained=true",
		xrplFeePolicyVersion, feeDrops,
	)
}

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

// Added, not maxed: going below the reserve fails tecINSUFFICIENT_RESERVE and still burns the fee.
func xrplRetainDrops(policyRetain *big.Int, reserveDrops int64) (*big.Int, error) {
	if policyRetain == nil || policyRetain.Sign() < 0 {
		return nil, fmt.Errorf(
			"%w: an XRPL consolidation needs a non-negative policy retain amount",
			ErrPolicyUnavailable,
		)
	}
	if reserveDrops <= 0 {
		// Every XRPL account owes a base reserve, so zero means unobserved, not none.
		return nil, fmt.Errorf(
			"%w: an XRPL consolidation needs an observed account reserve, got %d drops",
			ErrXRPLReserveUnobserved, reserveDrops,
		)
	}
	return new(big.Int).Add(new(big.Int).Set(policyRetain), big.NewInt(reserveDrops)), nil
}
