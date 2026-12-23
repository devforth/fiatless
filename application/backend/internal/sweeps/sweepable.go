package sweeps

import (
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/solanaoutbound"
)

// Checked at policy validation, before any hold exists; TRC-10 is absent (needs its own encoder).
var sweepableStandards = map[models.AssetStandard]map[string]bool{
	models.AssetStandardNative: {
		EIP155Profile.Namespace: true,
		TronProfile.Namespace:   true,
		SolanaProfile.Namespace: true,
		XRPLProfile.Namespace:   true,
	},
	models.AssetStandardEVMERC20:  {EIP155Profile.Namespace: true},
	models.AssetStandardTronTRC20: {TronProfile.Namespace: true},
	models.AssetStandardSolanaSPL: {SolanaProfile.Namespace: true},
	// No Token-2022: transfer hooks and fees make the amount received differ from the amount sent.
}

// Per family, not a flat list: an ERC-20 policy on Tron would encode a call the chain cannot run.
func Sweepable(standard models.AssetStandard, namespace string) bool {
	return sweepableStandards[standard][namespace]
}

func SweepableStandards() []models.AssetStandard {
	names := make([]models.AssetStandard, 0, len(sweepableStandards))
	for standard := range sweepableStandards {
		names = append(names, standard)
	}
	slices.Sort(names)
	return names
}

func canonicalPolicyAmount(raw string) (ledger.ExactAmount, error) {
	amount, err := ledger.ParseExactAmount(raw)
	if err != nil || amount.String() != raw {
		return ledger.ExactAmount{}, errors.New("amount is not canonical")
	}
	return amount, nil
}

// A policy amount in the asset's atomic units.
func PolicyAmountAtomic(raw string, decimals int) (*big.Int, error) {
	amount, err := canonicalPolicyAmount(raw)
	if err != nil || decimals < 0 || decimals > 255 {
		return nil, ErrPolicyUnavailable
	}
	atomic, err := amount.AtomicUnits(uint32(decimals))
	if err != nil || atomic.Sign() < 0 || atomic.BitLen() > 256 {
		return nil, ErrPolicyUnavailable
	}
	return atomic, nil
}

func validateAsset(
	namespace string, standard models.AssetStandard, decimals *int, minimum, retain ledger.ExactAmount,
) error {
	if !Sweepable(standard, namespace) {
		return fmt.Errorf(
			"sweep policy asset standard %q is not sweepable on namespace %q",
			standard, namespace,
		)
	}
	if decimals == nil || *decimals < 0 || *decimals > 255 {
		return errors.New("sweep policy asset requires bounded decimals")
	}
	for _, value := range []struct {
		name   string
		amount ledger.ExactAmount
	}{
		{name: "minimum sweep amount", amount: minimum},
		{name: "retain amount", amount: retain},
	} {
		units, err := value.amount.AtomicUnits(uint32(*decimals))
		if err != nil {
			return fmt.Errorf("%s precision: %w", value.name, err)
		}
		if units.BitLen() > 256 {
			return fmt.Errorf("%s exceeds EVM uint256", value.name)
		}
	}
	return nil
}

// A policy's amounts, canonical, or why its asset cannot sweep: asked when a person enters it and when the planner
// reads its row.
func ValidateEnteredPolicy(
	namespace string,
	standard models.AssetStandard,
	decimals *int,
	minimumSweepAmount string,
	retainAmount string,
) (string, string, error) {
	minimum, err := ledger.ParseExactAmount(strings.TrimSpace(minimumSweepAmount))
	if err != nil || minimum.IsZero() || minimum.Cmp(ledger.ExactAmount{}) < 0 {
		return "", "", errors.New("minimum sweep amount must be a positive decimal")
	}
	retain, err := ledger.ParseExactAmount(strings.TrimSpace(retainAmount))
	if err != nil || retain.Cmp(ledger.ExactAmount{}) < 0 {
		return "", "", errors.New("retain amount must be a non-negative decimal")
	}
	if _, err := ProfileFor(namespace); err != nil {
		return "", "", fmt.Errorf("sweep policies are not supported on %q: %w", namespace, err)
	}
	if err := validateAsset(namespace, standard, decimals, minimum, retain); err != nil {
		return "", "", err
	}
	if namespace == SolanaProfile.Namespace && standard == models.AssetStandardNative {
		floor, err := ledger.ExactAmountFromAtomic(big.NewInt(solanaoutbound.RentExemptMinimumLamports), 9)
		if err != nil || !retain.IsZero() && retain.Cmp(floor) < 0 {
			return "", "", fmt.Errorf("retain amount must be 0 or at least %s SOL, which covers the rent-exempt "+
				"minimum: the cluster refuses a sweep that leaves a deposit wallet below it, so the wallet would never "+
				"be swept", floor)
		}
	}
	return minimum.String(), retain.String(), nil
}
