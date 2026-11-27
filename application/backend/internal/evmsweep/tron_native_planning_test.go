package evmsweep

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/sweeps"

	"github.com/google/uuid"
)

// The schema's tron_resource arm refuses any non-zero EVM fee field, naming the constraint rather than the field.
func TestTronPlanZeroesEveryEVMFeeField(t *testing.T) {
	t.Parallel()
	claim := tronPlanClaimFixture(1_000_000)
	network := tronPlanNetworkFixture(t)
	plan, err := buildTronNativePlan(claim, network, flatFeePlan(claim, claim.RetainAtomic, 320_000, true))
	if err != nil {
		t.Fatalf("build a Tron plan: %v", err)
	}
	if plan.FeeMode != models.EVMSweepFeeModeTronResource {
		t.Fatalf("fee mode = %q, want tron_resource", plan.FeeMode)
	}
	zero := exactAtomic(big.NewInt(0))
	if plan.GasLimit != 0 {
		t.Fatalf("gas limit = %d, want 0", plan.GasLimit)
	}
	if plan.LegacyGasPriceAtomic.Cmp(zero) != 0 {
		t.Fatalf("legacy gas price = %s, want 0", plan.LegacyGasPriceAtomic)
	}
	if plan.MaxPriorityFeeAtomic.Cmp(zero) != 0 {
		t.Fatalf("max priority fee = %s, want 0", plan.MaxPriorityFeeAtomic)
	}
	if plan.MaxFeePerGasAtomic.Cmp(zero) != 0 {
		t.Fatalf("max fee per gas = %s, want 0", plan.MaxFeePerGasAtomic)
	}
	if plan.FeeObservedBaseFeeAtomic.Cmp(zero) != 0 {
		t.Fatalf("observed base fee = %s, want 0", plan.FeeObservedBaseFeeAtomic)
	}
	if plan.MaximumFeeAtomic.Cmp(exactAtomic(big.NewInt(320_000))) != 0 {
		t.Fatalf("maximum fee = %s, want 320000", plan.MaximumFeeAtomic)
	}
	// NULL, not zero: the column's `> 0` CHECK passes NULL and refuses zero.
	if plan.EIP155ChainID != nil {
		t.Fatalf("a Tron plan carries an EIP-155 fence: %d", *plan.EIP155ChainID)
	}
	// Anchored to the observation's block, not head: a mismatched pair would still satisfy conservation.
	if plan.FeeObservedBlockHash != claim.Observation.BlockHash {
		t.Fatalf("fee anchored to %q, want the observation's %q",
			plan.FeeObservedBlockHash, claim.Observation.BlockHash)
	}
	if plan.FeeQuoteStartedAt == nil {
		t.Fatal("a quoted plan carries no quote timestamp")
	}
	// base58check must survive verbatim; a case fold corrupts it.
	if plan.DestinationAddress != claim.Session.TreasuryAddress {
		t.Fatalf("destination = %q, want the session treasury %q",
			plan.DestinationAddress, claim.Session.TreasuryAddress)
	}
}

// Otherwise the fee-shape CHECK's `none` arm refuses the plan.
func TestTronPlanWithNoFeeIsInert(t *testing.T) {
	t.Parallel()
	claim := tronPlanClaimFixture(0)
	plan, err := buildTronNativePlan(claim, tronPlanNetworkFixture(t), unpricedPlan(claim, claim.RetainAtomic))
	if err != nil {
		t.Fatalf("build an unquoted plan: %v", err)
	}
	if plan.FeeMode != models.EVMSweepFeeModeNone || plan.FeePolicy != "none" {
		t.Fatalf("an unquoted plan is not inert: mode %q policy %q",
			plan.FeeMode, plan.FeePolicy)
	}
	if plan.FeeQuoteStartedAt != nil {
		t.Fatal("an unquoted plan carries a quote timestamp")
	}
	if plan.FeeObservedBlockHash != "" || plan.FeeProvider != "" {
		t.Fatalf("an unquoted plan carries fee provenance: hash %q provider %q",
			plan.FeeObservedBlockHash, plan.FeeProvider)
	}
	if plan.Outcome != models.EVMSweepNativePlanOutcomeZeroBalance {
		t.Fatalf("outcome = %q, want zero_balance", plan.Outcome)
	}
}

func TestTronPlanValidationRecomputesConservation(t *testing.T) {
	t.Parallel()
	claim := tronPlanClaimFixture(1_000_000)
	network := tronPlanNetworkFixture(t)
	plan, err := buildTronNativePlan(claim, network, flatFeePlan(claim, claim.RetainAtomic, 320_000, true))
	if err != nil {
		t.Fatalf("build a Tron plan: %v", err)
	}
	plan.PlanGeneration = 1

	if !validTronNativePlan(plan, claim, network) {
		t.Fatal("a freshly built plan failed its own validation")
	}

	// Only the amount changes, so only the recomputation can catch it.
	tampered := plan
	tampered.AmountAtomic = exactAtomic(
		new(big.Int).Add(plan.AmountAtomic.Coefficient(), big.NewInt(1)),
	)
	if validTronNativePlan(tampered, claim, network) {
		t.Fatal("a plan violating the conservation identity was accepted")
	}

	wrongMode := plan
	wrongMode.FeeMode = models.EVMSweepFeeModeEIP1559
	if validTronNativePlan(wrongMode, claim, network) {
		t.Fatal("a Tron plan with an EIP-1559 fee mode was accepted")
	}

	withFence := plan
	withFence.EIP155ChainID = eip155Fence(56)
	if validTronNativePlan(withFence, claim, network) {
		t.Fatal("a Tron plan carrying an EIP-155 fence was accepted")
	}

	driftedAnchor := plan
	driftedAnchor.FeeObservedBlockHash = "0x" + strings.Repeat("c", 64)
	if validTronNativePlan(driftedAnchor, claim, network) {
		t.Fatal("a plan whose fee anchor left the observation's block was accepted")
	}
}

// Without it the failure arrives after a node round trip, as a fee-shape constraint violation.
func TestTronPlanningNetworkRequiresAPolicyDigest(t *testing.T) {
	t.Parallel()
	node := stubTronNode{
		reference: "0x2b6653dc",
		prices:    TronFeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 210},
	}
	valid := "sha256:" + strings.Repeat("a", 64)

	if _, err := NewTronPlanningNetwork(
		uuid.New(), "0x2b6653dc", "trongrid", node, valid,
	); err != nil {
		t.Fatalf("a valid planning network was refused: %v", err)
	}
	for name, digest := range map[string]string{
		"empty":         "",
		"no prefix":     strings.Repeat("a", 64),
		"wrong length":  "sha256:" + strings.Repeat("a", 63),
		"uppercase hex": "sha256:" + strings.Repeat("A", 64),
		"wrong algo":    "sha512:" + strings.Repeat("a", 64),
	} {
		_, err := NewTronPlanningNetwork(
			uuid.New(), "0x2b6653dc", "trongrid", node, digest,
		)
		if err == nil || !strings.Contains(
			err.Error(), "Tron sweep planning requires a sha256 fee policy digest",
		) {
			t.Fatalf("%s digest (%q): err = %v, want the digest refusal", name, digest, err)
		}
	}
}

func tronPlanNetworkFixture(t *testing.T) TronPlanningNetwork {
	t.Helper()
	network, err := NewTronPlanningNetwork(
		uuid.New(), "0x2b6653dc", "trongrid",
		stubTronNode{
			reference: "0x2b6653dc",
			prices:    TronFeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 210},
		},
		"sha256:"+strings.Repeat("a", 64),
	)
	if err != nil {
		t.Fatalf("build a Tron planning network: %v", err)
	}
	return network
}

func tronPlanClaimFixture(ceiling int64) nativePlanClaim {
	sessionID, itemID, observationID := uuid.New(), uuid.New(), uuid.New()
	blockchainID, chainAssetID := uuid.New(), uuid.New()
	return nativePlanClaim{
		Session: planningSessionRow{
			SessionID: sessionID, BlockchainID: blockchainID,
			ChainAssetID: chainAssetID,
			// Mixed-case on purpose: a case fold downstream would corrupt it.
			TreasuryAddress:   "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
			SweepPolicyDigest: "sha256:" + strings.Repeat("b", 64),
		},
		Item: nativePlanItem{
			ItemID: itemID, Namespace: TronProfile.Namespace, ChainID: 0,
			SourceAddress: "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf",
		},
		Observation: models.EVMSweepBalanceObservation{
			ID: observationID, BlockHash: "0x" + strings.Repeat("a", 64),
			BlockPosition: 1234,
		},
		MinimumAtomic: big.NewInt(10_000),
		RetainAtomic:  big.NewInt(5_000),
		CeilingAtomic: big.NewInt(ceiling),
	}
}

// Stamp the quote with the database clock: a skewed Go clock intermittently fails the planned_at CHECK.
func TestFeeQuoteRefusesAnUnstampedClock(t *testing.T) {
	t.Parallel()
	claim := tronPlanClaimFixture(1_000_000)
	network := tronPlanNetworkFixture(t)

	_, err := sweeps.PriceTronNative(context.Background(), network.node, network.pricing(),
		nativeHolding(claim, claim.RetainAtomic), func() (time.Time, error) { return time.Time{}, nil })
	if err == nil ||
		!strings.Contains(err.Error(), "Tron fee quote requires a database timestamp") {
		t.Fatalf("a fee quote with no database timestamp gave %v, "+
			"want the unstamped-clock refusal", err)
	}
}

// What sweeps prices for claim at a flat fee: the source's own on Tron and XRPL, the treasury's on Solana.
func flatFeePlan(claim nativePlanClaim, retain *big.Int, fee int64, sourcePays bool) sweeps.Plan {
	maxFee := big.NewInt(fee)
	term := maxFee
	if !sourcePays {
		term = nil
	}
	verdict, amount := sweeps.Amount(claim.CeilingAtomic, claim.MinimumAtomic, retain, term)
	return sweeps.Plan{
		Verdict: verdict, Amount: amount, MaxFee: maxFee,
		Quote: &sweeps.Quote{
			StartedAt: claim.Observation.ObservedAt, BlockHash: claim.Observation.BlockHash,
			BlockPosition: claim.Observation.BlockPosition,
		},
	}
}

// What sweeps answers for a balance at or below its minimum: a verdict, and no fee asked.
func unpricedPlan(claim nativePlanClaim, retain *big.Int) sweeps.Plan {
	verdict, amount := sweeps.Amount(claim.CeilingAtomic, claim.MinimumAtomic, retain, nil)
	return sweeps.Plan{Verdict: verdict, Amount: amount, MaxFee: new(big.Int)}
}
