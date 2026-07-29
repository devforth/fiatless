package evmsweep

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"

	"fiatless/internal/models"
)

// xrplDropsFeeMode is the fee_mode migration 102 added for this family.
//
// It is declared here rather than in internal/models for a scope reason and a
// safety one: the constant belongs to the lane that writes it, and a typed alias
// next to its own arithmetic cannot be picked up by an EVM path that has no
// drops dimension.
const xrplDropsFeeMode = models.EVMSweepFeeMode("xrpl_drops")

// xrplSweepFeePolicy is the fee_policy every XRPL sweep plan records.
//
// The schema requires one of 'slow', 'normal', 'fast' -- a speed dimension that
// exists because an EVM sender chooses a gas price. XRPL has no such choice for
// a consolidation: a transaction either offers at least the open-ledger cost or
// it queues, and this lane offers a fixed cap. The constant is named once for the
// same reason Tron's and Solana's are: two planners drifting to different
// literals would make two plans on one chain claim to have been quoted under
// different policies.
const xrplSweepFeePolicy = "normal"

// xrplMaxFeeDrops bounds what this lane accepts as a transaction fee.
//
// XRPL's reference fee is 10 drops and the open-ledger cost escalates under
// load, so the offered fee is configured rather than compiled in -- but a
// configuration of one XRP per consolidation would quote a ceiling that dwarfs
// most deposits and take a hold to match. Refusing is safer than reserving it.
//
// One XRP is 1_000_000 drops, and that is the number: at XRPL's scale of 6 this
// is a whole unit of the native asset, which is the same order of magnitude
// Solana's per-signature cap uses for exactly the same reason.
const xrplMaxFeeDrops = int64(1_000_000)

// xrplFeePolicyVersion names the SHAPE of the rule below, not its inputs.
//
// Bump it when the WAY an XRPL fee ceiling is derived changes -- reading the
// open-ledger cost from the node, say, instead of offering a fixed cap. The
// offered fee is already inside the digest, so changing that does not need a
// bump.
const xrplFeePolicyVersion = "xrpl-sweep-fee-v1"

// XRPLFeePolicyDigest is the value an XRPL plan pins as its fee policy digest.
//
// A plan records the digest of the policy it was quoted under so a later reader
// can tell whether two plans are comparable. It is DERIVED from the input rather
// than configured, exactly as Tron's and Solana's are: a hand-set digest would
// stay constant while the offered fee changed underneath it, and plans quoted
// under the old and the new rule would claim to share a policy.
func XRPLFeePolicyDigest(feeDrops int64) string {
	sum := sha256.Sum256([]byte(xrplFeePolicyDigestInput(feeDrops)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// xrplFeePolicyDigestInput is the canonical string the digest hashes. It is a
// named function so a test can prove the digest actually depends on the fee,
// rather than re-deriving the format string and proving nothing.
func xrplFeePolicyDigestInput(feeDrops int64) string {
	return fmt.Sprintf(
		"%s:fee_drops=%d:paid_by=source:reserve_retained=true",
		xrplFeePolicyVersion, feeDrops,
	)
}

// xrplMaximumFeeDrops validates the offered fee and returns it as the plan's
// ceiling.
//
// # Why there is no arithmetic here at all
//
// On EVM the ceiling is gas limit times price; on Solana it is a per-signature
// base fee times two signatures plus rent. On XRPL a Payment offers exactly one
// number and the ledger burns at most that, so the ceiling IS the offered fee
// and a function that multiplied anything would be inventing a dimension the
// protocol does not have.
//
// It is still a function rather than a bare field read, because the bounds are
// the part that matters and they must be applied in exactly one place: at
// network construction, so a misconfigured deployment fails at startup, and
// again at each quote, so a value that somehow changed underneath cannot reach a
// plan.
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

// xrplRetainDrops is what an XRPL consolidation must leave behind: the policy's
// own retain amount PLUS the account reserve the ledger requires.
//
// # This is the whole reserve rule, and it is one addition
//
// An XRPL account may not spend below base + owner_count * increment. Every
// ledger object it holds -- a trust line above all -- costs one increment, so
// sweeping to zero would not merely empty the account, it would make the account
// unusable and strand the trust lines its future deposits need. The Payment
// would fail with tecINSUFFICIENT_RESERVE after burning its fee, and a lane that
// retried it would burn the fee again every cycle.
//
// Expressing it as RETAIN rather than as a separate subtraction is what makes it
// enforceable. ck_evm_sweep_native_plans_outcome already asserts
// `balance_ceiling = retain + maximum_fee + amount` for this fee mode, so the
// reserve being inside retain means the money CHECK the database already runs is
// the reserve rule. Migration 103's trigger then proves the retain covers the
// reserve the plan's own observation recorded, which is the half a CHECK cannot
// do because it cannot read another table.
//
// The two are ADDED rather than maximised. They mean different things: the
// reserve is what the ledger will not let the account spend, and the policy's
// retain is what the operator additionally wants left behind. Taking the larger
// of the two would silently discard whichever intent was smaller.
func xrplRetainDrops(policyRetain *big.Int, reserveDrops int64) (*big.Int, error) {
	if policyRetain == nil || policyRetain.Sign() < 0 {
		return nil, fmt.Errorf(
			"%w: an XRPL consolidation needs a non-negative policy retain amount",
			ErrPolicyUnavailable,
		)
	}
	if reserveDrops <= 0 {
		// Zero is not "no reserve". Every XRPL account that exists owes at least
		// the base reserve, so a zero here means the reserve was never observed --
		// and treating an unobserved reserve as none is exactly the fail-open every
		// reserve check in this codebase is written to avoid.
		return nil, fmt.Errorf(
			"%w: an XRPL consolidation needs an observed account reserve, got %d drops",
			ErrXRPLReserveUnobserved, reserveDrops,
		)
	}
	return new(big.Int).Add(new(big.Int).Set(policyRetain), big.NewInt(reserveDrops)), nil
}
