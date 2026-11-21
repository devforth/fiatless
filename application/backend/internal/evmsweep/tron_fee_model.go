package evmsweep

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"

	"fiatless/internal/tronoutbound"
)

// Over-estimates, as the size is known only after signing; tronoutbound proves them against its builder.
const (
	tronNativeTransferBytes = int64(tronoutbound.NativeTransferBandwidthBytes)
	tronTRC20TransferBytes  = int64(tronoutbound.TRC20TransferBandwidthBytes)
)

const tronSweepFeePolicy = "normal"

// Bump only for a plan that must never be signed: a bump makes every unsigned plan a conflict at deploy, while signing
// re-quotes the token leg anyway (stillPriced). The byte constants are already in the digest.
const tronFeePolicyVersion = "tron-sweep-fee-v3"

func TronFeePolicyDigest() string {
	sum := sha256.Sum256([]byte(tronFeePolicyDigestInput(
		tronNativeTransferBytes, tronTRC20TransferBytes,
	)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func tronFeePolicyDigestInput(nativeBytes, trc20Bytes int64) string {
	return fmt.Sprintf(
		"%s:native_bytes=%d:trc20_bytes=%d:free_resources_ignored=true"+
			":top_up_assumes_account_activation=true",
		tronFeePolicyVersion, nativeBytes, trc20Bytes,
	)
}

type TronFeeRequirement struct {
	Bandwidth int64
	Energy    int64
	// Tron charges the sender an activation fee when the destination account does not exist yet.
	RequiresAccountCreation bool
}

func TronNativeTransferRequirement() TronFeeRequirement {
	return TronFeeRequirement{Bandwidth: tronNativeTransferBytes}
}

// Always assumes activation: under-reserving would burn treasury TRX outside the hold.
func TronAccountActivatingTransferRequirement() TronFeeRequirement {
	return TronFeeRequirement{
		Bandwidth: tronNativeTransferBytes, RequiresAccountCreation: true,
	}
}

// energy is the ceiling the token can reach (tronoutbound.TRC20FeeLimitEnergy).
func TronTRC20TransferRequirement(energy int64) TronFeeRequirement {
	return TronFeeRequirement{Bandwidth: tronTRC20TransferBytes, Energy: energy}
}

// Ignores free and staked resources: they may be spent by the time the pinned plan is sent.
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
	energyFee, err := tronMultiply(requirement.Energy, prices.EnergyPerUnit)
	if err != nil {
		return 0, fmt.Errorf("energy fee: %w", err)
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
	if total <= 0 {
		return 0, errors.New("Tron fee ceiling computed as zero")
	}
	return total, nil
}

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
