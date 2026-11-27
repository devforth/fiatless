package sweeps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"time"

	"fiatless/internal/xrploutbound"
)

var (
	ErrXRPLPlanningNode        = errors.New("XRPL sweep planning node identity is invalid")
	ErrXRPLBalanceBehindLedger = errors.New(
		"XRPL node validated balance is below the confirmed canonical balance",
	)
	ErrXRPLReserveUnobserved = errors.New(
		"XRPL account reserve has not been observed",
	)
)

const XRPLMaxFeeDrops = int64(1_000_000)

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

func XRPLMaximumFeeDrops(feeDrops int64) (int64, error) {
	if feeDrops <= 0 {
		return 0, fmt.Errorf(
			"an XRPL consolidation fee of %d drops is not usable: a zero or negative "+
				"fee would quote a consolidation as costing nothing", feeDrops,
		)
	}
	if feeDrops > XRPLMaxFeeDrops {
		return 0, fmt.Errorf(
			"an XRPL consolidation fee of %d drops exceeds the %d drop ceiling this lane accepts",
			feeDrops, XRPLMaxFeeDrops,
		)
	}
	return feeDrops, nil
}

// Added, not maxed: going below the reserve fails tecINSUFFICIENT_RESERVE and still burns the fee.
func XRPLRetainDrops(policyRetain *big.Int, reserveDrops int64) (*big.Int, error) {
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

// A native sweep, the only kind (deposit wallets hold no trust lines): the source burns the fee and keeps its reserve,
// so amount = ceiling - (retain + reserve) - fee. holding.Retain carries the reserve, as XRPLRetainDrops adds it.
func PriceXRPLNative(
	ctx context.Context, node ReferenceNode, network ReferenceNetwork, feeDrops int64, holding Holding, now Clock,
) (Plan, error) {
	return priceReferenceNative(holding, now, true, func(startedAt time.Time) (int64, error) {
		// Identity first: a node on the wrong network returns a well-formed quote for another chain.
		if err := identifyReference(ctx, network.BlockchainID, network.Reference, node, ErrXRPLPlanningNode); err != nil {
			return 0, err
		}
		if startedAt.IsZero() {
			return 0, errors.New("XRPL fee quote requires a database timestamp")
		}
		maximumFee, err := XRPLMaximumFeeDrops(feeDrops)
		if err != nil {
			return 0, fmt.Errorf("%w: %v", ErrXRPLPlanningNode, err)
		}
		// Anchored to the observation's canonical ledger, where the balance was projected, not the head.
		if holding.BlockHash == "" {
			return 0, fmt.Errorf("%w: observation carries no canonical ledger hash", ErrXRPLPlanningNode)
		}
		return maximumFee, nil
	})
}

// An address nobody funded yet (actNotFound) holds nothing: a zero balance, never an error to retry. An account the
// ledger has credited cannot be missing, so that is the node behind.
func XRPLUnfunded(readErr error, confirmed *big.Int) (bool, error) {
	if !errors.Is(readErr, xrploutbound.ErrAccountNotFound) {
		return false, nil
	}
	if confirmed.Sign() != 0 {
		return true, ErrXRPLBalanceBehindLedger
	}
	return true, nil
}

// The treasury's AccountRoot flags a consolidation, which carries no tag and no preauthorization, cannot pass.
const (
	xrplRequireDestTag = uint32(0x00020000)
	xrplDepositAuth    = uint32(0x01000000)
)

// Why the treasury cannot receive a consolidation, each a treasury_refuses verdict that charges nothing.
const (
	XRPLTreasuryUnfunded  = "treasury_account_unfunded"
	XRPLTreasuryNeedsTag  = "treasury_requires_destination_tag"
	XRPLTreasuryNeedsAuth = "treasury_requires_deposit_authorization"
)

// Why the treasury, read with flags or readErr, cannot receive a consolidation of amountDrops, "" if it can; a read
// that failed is no answer.
func XRPLTreasuryRefusal(flags uint32, readErr error, amountDrops, baseReserveDrops int64) (string, error) {
	switch {
	case errors.Is(readErr, xrploutbound.ErrAccountNotFound):
		if amountDrops < baseReserveDrops {
			return XRPLTreasuryUnfunded, nil
		}
		return "", nil
	case readErr != nil:
		return "", readErr
	case flags&xrplRequireDestTag != 0:
		return XRPLTreasuryNeedsTag, nil
	case flags&xrplDepositAuth != 0:
		return XRPLTreasuryNeedsAuth, nil
	}
	return "", nil
}
