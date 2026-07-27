package evmsweep

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
)

// Transaction sizes in bytes, used to price bandwidth.
//
// These are deliberate OVER-estimates. The exact size is known only once the
// transaction is signed, and this number feeds a fee CEILING that is pinned into
// an immutable plan row before signing — so an under-estimate produces a ceiling
// the real transaction exceeds, which is not a ceiling at all. A generous
// constant costs a slightly larger hold, and the hold's unused portion is never
// spent: evm_sweep_fee_settlements records what was actually charged and the hold
// is consumed against that.
//
// Measured sizes are roughly 270 and 345 bytes; these carry ~15% headroom for
// signature and field-encoding variation.
const (
	tronNativeTransferBytes = int64(320)
	tronTRC20TransferBytes  = int64(400)
)

// tronSweepFeePolicy is the fee_policy every Tron sweep plan and leg records.
//
// The schema requires one of 'slow', 'normal', 'fast' -- a speed dimension that
// exists because an EVM sender chooses a gas price. Tron has no such choice: the
// bandwidth and energy prices are set by chain governance and every sender pays
// them. So the value is a constant, and it is named here rather than repeated as
// a literal in the two planners, because two planners drifting to different
// literals would make a native and a token plan on one chain claim to have been
// quoted under different policies.
const tronSweepFeePolicy = "normal"

// tronFeePolicyVersion names the shape of the rule below, not its inputs.
//
// Bump it when the WAY a Tron fee ceiling is derived changes -- a new resource
// dimension, a different rounding rule. The byte constants are already inside
// the digest, so changing one of those does not need a bump.
const tronFeePolicyVersion = "tron-sweep-fee-v2"

// TronFeePolicyDigest is the value a Tron plan pins as its fee policy digest.
//
// A plan records the digest of the policy it was quoted under so a later reader
// can tell whether two plans are comparable. On EVM that digest covers a
// configured NetworkPolicy; Tron has no such configuration -- its prices come
// from chain governance and are read fresh per quote -- so what is left to pin is
// the DERIVATION: the byte estimates and the fact that free resources are
// deliberately ignored.
//
// Deriving it here rather than accepting a configured string is the point. A
// hand-set digest would stay constant while tronNativeTransferBytes changed
// underneath it, and every plan quoted under the old and new rules would claim to
// share a policy. This way that edit changes the digest, and plans from before
// and after are correctly distinguishable.
func TronFeePolicyDigest() string {
	sum := sha256.Sum256([]byte(tronFeePolicyDigestInput(
		tronNativeTransferBytes, tronTRC20TransferBytes,
	)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// tronFeePolicyDigestInput is the canonical string the digest hashes. It is a
// named function so a test can prove the digest actually depends on the fee
// constants, rather than re-deriving the format string and proving nothing.
func tronFeePolicyDigestInput(nativeBytes, trc20Bytes int64) string {
	return fmt.Sprintf(
		"%s:native_bytes=%d:trc20_bytes=%d:free_resources_ignored=true"+
			":top_up_assumes_account_activation=true",
		tronFeePolicyVersion, nativeBytes, trc20Bytes,
	)
}

// TronFeeRequirement is what a transaction will consume from the chain.
type TronFeeRequirement struct {
	// Bandwidth is the transaction's size in bytes.
	Bandwidth int64
	// Energy is the constant-call estimate for a contract call, and zero for a
	// plain TRX transfer, which spends only bandwidth.
	Energy int64
	// RequiresAccountCreation adds the chain's account-activation fee, which the
	// SENDER pays when the destination does not yet exist.
	RequiresAccountCreation bool
}

// TronNativeTransferRequirement is the requirement for a plain TRX transfer.
func TronNativeTransferRequirement() TronFeeRequirement {
	return TronFeeRequirement{Bandwidth: tronNativeTransferBytes}
}

// TronAccountActivatingTransferRequirement is a TRX transfer to an address that
// may not exist in the account store yet.
//
// It is used for a sweep gas top-up, and it ALWAYS assumes activation is owed
// rather than reading whether the destination exists. Two reasons, both about
// the gap between planning and sending: the ceiling is pinned into an immutable
// plan row and the transfer happens later, so an address that looked activated
// at quote time is not a guarantee; and the case a top-up exists for is
// precisely an address that has never held TRX, i.e. one that is unactivated.
// Over-reserving is self-correcting -- evm_sweep_fee_settlements records what
// was actually charged and the hold is consumed against that -- whereas
// under-reserving burns treasury TRX the reservation never covered.
func TronAccountActivatingTransferRequirement() TronFeeRequirement {
	return TronFeeRequirement{
		Bandwidth: tronNativeTransferBytes, RequiresAccountCreation: true,
	}
}

// TronTRC20TransferRequirement is the requirement for a TRC-20 transfer, given
// the energy a constant-call estimated.
func TronTRC20TransferRequirement(energy int64) TronFeeRequirement {
	return TronFeeRequirement{Bandwidth: tronTRC20TransferBytes, Energy: energy}
}

// tronMaximumFeeSun computes the fee ceiling in SUN.
//
// # Why available bandwidth and energy are deliberately NOT arguments
//
// Tron charges a transaction against the sender's free and staked resources
// first, and burns TRX only for the shortfall. It is therefore tempting to read
// those balances and shrink the ceiling — the shipped withdrawal path does
// exactly that, correctly, because it prices and sends in one breath.
//
// A sweep cannot. The ceiling is pinned into an immutable plan row and the
// transaction is signed and broadcast later, and free bandwidth regenerates and
// is consumed by anything else the address does in between. A ceiling computed
// from resources that have since been spent is a ceiling the real fee exceeds,
// and the transaction would then burn TRX the reservation never covered.
//
// So the ceiling assumes NO free resource. It over-reserves for a staked
// address, which is safe and self-correcting: the hold's unused portion is never
// spent, because evm_sweep_fee_settlements records what was actually charged and
// the hold is consumed against those records rather than against the ceiling.
// AccountResourceAtHead remains on the node interface for observability and for
// the skip decision, not for this.
func tronMaximumFeeSun(
	requirement TronFeeRequirement,
	prices TronFeePrices,
) (int64, error) {
	if requirement.Bandwidth <= 0 {
		return 0, fmt.Errorf(
			"Tron fee requirement needs a positive transaction size, got %d",
			requirement.Bandwidth,
		)
	}
	if requirement.Energy < 0 {
		return 0, fmt.Errorf(
			"Tron fee requirement energy cannot be negative, got %d", requirement.Energy,
		)
	}
	if prices.BandwidthPerByte <= 0 || prices.EnergyPerUnit <= 0 {
		return 0, errors.New("Tron fee prices must both be positive to quote a ceiling")
	}

	bandwidthFee, err := tronMultiply(requirement.Bandwidth, prices.BandwidthPerByte)
	if err != nil {
		return 0, fmt.Errorf("bandwidth fee: %w", err)
	}
	energyFee := int64(0)
	if requirement.Energy > 0 {
		energyFee, err = tronMultiply(requirement.Energy, prices.EnergyPerUnit)
		if err != nil {
			return 0, fmt.Errorf("energy fee: %w", err)
		}
	}
	activationFee := int64(0)
	if requirement.RequiresAccountCreation {
		if prices.AccountCreationSun < 0 {
			return 0, errors.New("Tron account creation fee is negative")
		}
		activationFee = prices.AccountCreationSun
	}
	if bandwidthFee > math.MaxInt64-energyFee {
		return 0, errors.New("Tron fee ceiling overflows int64")
	}
	total := bandwidthFee + energyFee
	if total > math.MaxInt64-activationFee {
		return 0, errors.New("Tron fee ceiling overflows int64")
	}
	total += activationFee
	// A zero ceiling would satisfy the schema's `maximum_fee_atomic > 0` check
	// nowhere and, worse, would mean a plan claiming a sweep costs nothing.
	if total <= 0 {
		return 0, errors.New("Tron fee ceiling computed as zero")
	}
	return total, nil
}

// tronMultiply multiplies with an explicit overflow check.
//
// Both operands come from a node — a governance-set price and a constant-call
// energy estimate — so neither is bounded by anything this process controls. A
// silent wrap would produce a small or negative ceiling from two large inputs,
// which is the direction that loses money.
func tronMultiply(left, right int64) (int64, error) {
	if left == 0 || right == 0 {
		return 0, nil
	}
	product := left * right
	if product/right != left {
		return 0, fmt.Errorf("%d * %d overflows int64", left, right)
	}
	return product, nil
}
