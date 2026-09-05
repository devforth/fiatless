package evmsweep

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
)

// Transaction sizes in bytes, used to price bandwidth. These over-estimate:
// the exact size is known only after signing, and this feeds a fee ceiling
// pinned into an immutable plan row, so an under-estimate is no ceiling at all.
// Measured sizes are roughly 270 and 345 bytes; the unused part of a hold is
// never spent, because evm_sweep_fee_settlements records what was charged.
const (
	tronNativeTransferBytes = int64(320)
	tronTRC20TransferBytes  = int64(400)
)

// tronSweepFeePolicy is the fee_policy every Tron plan and leg records. The
// schema requires slow/normal/fast; Tron's prices are set by governance with no
// speed to choose, and one constant keeps both planners on the same literal.
const tronSweepFeePolicy = "normal"

// tronFeePolicyVersion names the shape of the derivation, not its inputs: bump
// it when the way a ceiling is derived changes. The byte constants are already
// inside the digest.
const tronFeePolicyVersion = "tron-sweep-fee-v2"

// TronFeePolicyDigest is the fee policy digest a Tron plan pins. Tron has no
// configured NetworkPolicy to digest (prices are read fresh from governance), so
// what is pinned is the derivation: the byte estimates and the rule that free
// resources are ignored. Deriving it means a changed byte constant changes the
// digest, and plans from before and after stay distinguishable.
func TronFeePolicyDigest() string {
	sum := sha256.Sum256([]byte(tronFeePolicyDigestInput(
		tronNativeTransferBytes, tronTRC20TransferBytes,
	)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// tronFeePolicyDigestInput is the canonical string the digest hashes.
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
// may not exist in the account store yet, used for a sweep gas top-up. It always
// assumes activation is owed: the ceiling is pinned before the send, and the
// address a top-up exists for is precisely one that has never held TRX.
// Over-reserving is self-correcting through evm_sweep_fee_settlements;
// under-reserving burns treasury TRX outside the hold.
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

// tronMaximumFeeSun computes the fee ceiling in SUN, assuming no free resource.
// Tron burns TRX only for the shortfall after free and staked resources, and the
// withdrawal path prices those because it sends immediately; a sweep ceiling is
// pinned into an immutable plan and sent later, after free bandwidth has been
// spent by anything else the address did. Over-reserving a staked address is
// safe: the hold is consumed against evm_sweep_fee_settlements, not the ceiling.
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
	// The tron_resource fee-shape arm requires maximum_fee_atomic > 0.
	if total <= 0 {
		return 0, errors.New("Tron fee ceiling computed as zero")
	}
	return total, nil
}

// tronMultiply multiplies with an overflow check: both operands come from a
// node, and a silent wrap makes a small or negative ceiling from large inputs.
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
