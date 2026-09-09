package evmsweep

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/models"

	"github.com/google/uuid"
)

// TestTronAndEVMPlanArithmeticCannotDiverge is the reason
// calculateTronNativePlan exists as a near-copy rather than as a rewrite.
//
// Both functions produce the amount that satisfies the conservation identity the
// schema enforces: ceiling = retain + maximum_fee + amount. The EVM one takes an
// *evmoutbound.TransferFeeEstimate, which a Tron plan cannot construct, so a
// second function was unavoidable — and a second implementation of money
// arithmetic is exactly where a silent drift lives.
//
// This test pins them together on the same inputs, including the boundary that is
// easiest to get wrong: the threshold comparison is strictly greater-than, so an
// available amount exactly equal to the minimum is BELOW threshold, not a
// transfer.
func TestTronAndEVMPlanArithmeticCannotDiverge(t *testing.T) {
	for name, testCase := range map[string]struct {
		ceiling, minimum, retain, fee int64
	}{
		"comfortable transfer":       {ceiling: 1_000_000, minimum: 10_000, retain: 5_000, fee: 320_000},
		"exactly at the threshold":   {ceiling: 335_001, minimum: 10_000, retain: 5_000, fee: 320_000},
		"one above the threshold":    {ceiling: 335_002, minimum: 10_000, retain: 5_000, fee: 320_000},
		"fee consumes everything":    {ceiling: 320_000, minimum: 1, retain: 0, fee: 320_000},
		"fee exceeds the balance":    {ceiling: 100, minimum: 1, retain: 0, fee: 320_000},
		"zero balance":               {ceiling: 0, minimum: 1, retain: 0, fee: 320_000},
		"retain consumes everything": {ceiling: 5_000, minimum: 1, retain: 5_000, fee: 0},
	} {
		ceiling := big.NewInt(testCase.ceiling)
		minimum := big.NewInt(testCase.minimum)
		retain := big.NewInt(testCase.retain)
		fee := big.NewInt(testCase.fee)

		tronOutcome, tronAmount := calculateTronNativePlan(ceiling, minimum, retain, fee)
		evmOutcome, evmAmount := calculateNativePlan(
			ceiling, minimum, retain,
			&evmoutbound.TransferFeeEstimate{MaximumFeeAtomic: fee},
		)
		if tronOutcome != evmOutcome {
			t.Fatalf("%s: outcomes diverged — tron %q, evm %q",
				name, tronOutcome, evmOutcome)
		}
		if tronAmount.Cmp(evmAmount) != 0 {
			t.Fatalf("%s: amounts diverged — tron %s, evm %s", name, tronAmount, evmAmount)
		}
		// And where a transfer is planned, the conservation identity must hold
		// exactly. The schema CHECKs this too; recomputing here means a drift is
		// caught in a unit test rather than as a failing INSERT.
		if tronOutcome == models.EVMSweepNativePlanOutcomeTransfer {
			spent := new(big.Int).Add(retain, fee)
			spent.Add(spent, tronAmount)
			if spent.Cmp(ceiling) != 0 {
				t.Fatalf("%s: retain+fee+amount = %s, want ceiling %s",
					name, spent, ceiling)
			}
		}
	}

	// The no-fee path must also agree.
	ceiling, minimum, retain := big.NewInt(1_000), big.NewInt(10), big.NewInt(100)
	tronOutcome, tronAmount := calculateTronNativePlan(ceiling, minimum, retain, nil)
	evmOutcome, evmAmount := calculateNativePlan(ceiling, minimum, retain, nil)
	if tronOutcome != evmOutcome || tronAmount.Cmp(evmAmount) != 0 {
		t.Fatalf("the no-fee paths diverged: tron %q/%s, evm %q/%s",
			tronOutcome, tronAmount, evmOutcome, evmAmount)
	}
}

// TestTronPlanZeroesEveryEVMFeeField pins the shape migration 34's
// `tron_resource` arm demands.
//
// That CHECK requires gas_limit, both gas prices, the priority fee and the
// observed base fee to be ZERO. A non-zero in any of them is a Tron plan claiming
// a fee dimension the chain does not have, and the insert would be refused — but
// the error names a fee-shape constraint, not the field, so pinning them here
// makes the diagnosis a unit test instead of a database trace.
func TestTronPlanZeroesEveryEVMFeeField(t *testing.T) {
	claim := tronPlanClaimFixture(1_000_000)
	network := tronPlanNetworkFixture(t)
	fee := &referenceNativeFeeEvidence{
		maximumFeeAtomic: 320_000,
		quoteStartedAt:   claim.Observation.ObservedAt,
		blockHash:        claim.Observation.BlockHash,
		blockPosition:    claim.Observation.BlockPosition,
	}

	plan, err := buildTronNativePlan(claim, network, fee)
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
	// The fee that IS charged must be present and positive, or the plan asserts
	// the sweep is free.
	if plan.MaximumFeeAtomic.Cmp(exactAtomic(big.NewInt(320_000))) != 0 {
		t.Fatalf("maximum fee = %s, want 320000", plan.MaximumFeeAtomic)
	}
	// No EIP-155 fence: NULL, not zero. The column keeps its `> 0` CHECK, which
	// NULL satisfies and zero violates.
	if plan.EIP155ChainID != nil {
		t.Fatalf("a Tron plan carries an EIP-155 fence: %d", *plan.EIP155ChainID)
	}
	// The quote must be anchored to the OBSERVATION's block, not the node's head:
	// that is the block the confirmed balance was projected at, and pairing a
	// balance from one block with a fee from another would still satisfy the
	// conservation identity.
	if plan.FeeObservedBlockHash != claim.Observation.BlockHash {
		t.Fatalf("fee anchored to %q, want the observation's %q",
			plan.FeeObservedBlockHash, claim.Observation.BlockHash)
	}
	if plan.FeeQuoteStartedAt == nil {
		t.Fatal("a quoted plan carries no quote timestamp")
	}
	// The treasury must not have been re-folded: a base58check destination has to
	// survive verbatim.
	if plan.DestinationAddress != claim.Session.TreasuryAddress {
		t.Fatalf("destination = %q, want the session treasury %q",
			plan.DestinationAddress, claim.Session.TreasuryAddress)
	}
}

// TestTronPlanWithNoFeeIsInert covers the skip path: a plan that quoted nothing
// must look like it quoted nothing, or the fee-shape CHECK's `none` arm refuses it.
func TestTronPlanWithNoFeeIsInert(t *testing.T) {
	claim := tronPlanClaimFixture(0)
	plan, err := buildTronNativePlan(claim, tronPlanNetworkFixture(t), nil)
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

// TestTronPlanValidationRecomputesConservation proves the replay check would
// reject a plan whose amount does not satisfy the identity, rather than trusting
// that the database already did.
func TestTronPlanValidationRecomputesConservation(t *testing.T) {
	claim := tronPlanClaimFixture(1_000_000)
	network := tronPlanNetworkFixture(t)
	fee := &referenceNativeFeeEvidence{
		maximumFeeAtomic: 320_000,
		quoteStartedAt:   claim.Observation.ObservedAt,
		blockHash:        claim.Observation.BlockHash,
		blockPosition:    claim.Observation.BlockPosition,
	}
	plan, err := buildTronNativePlan(claim, network, fee)
	if err != nil {
		t.Fatalf("build a Tron plan: %v", err)
	}
	plan.PlanGeneration = 1

	if !validTronNativePlan(plan, claim, network) {
		t.Fatal("a freshly built plan failed its own validation")
	}

	// Tamper with the amount only. The identity no longer holds, and nothing else
	// about the row changed — so only the recomputation can catch it.
	tampered := plan
	tampered.AmountAtomic = exactAtomic(
		new(big.Int).Add(plan.AmountAtomic.Coefficient(), big.NewInt(1)),
	)
	if validTronNativePlan(tampered, claim, network) {
		t.Fatal("a plan violating the conservation identity was accepted")
	}

	// An EVM fee mode on a Tron plan must be rejected outright.
	wrongMode := plan
	wrongMode.FeeMode = models.EVMSweepFeeModeEIP1559
	if validTronNativePlan(wrongMode, claim, network) {
		t.Fatal("a Tron plan with an EIP-1559 fee mode was accepted")
	}

	// A fence appearing on a Tron plan must be rejected in that direction too.
	withFence := plan
	withFence.EIP155ChainID = eip155Fence(56)
	if validTronNativePlan(withFence, claim, network) {
		t.Fatal("a Tron plan carrying an EIP-155 fence was accepted")
	}

	// And a fee anchored somewhere other than the observation's block.
	driftedAnchor := plan
	driftedAnchor.FeeObservedBlockHash = "0x" + strings.Repeat("c", 64)
	if validTronNativePlan(driftedAnchor, claim, network) {
		t.Fatal("a plan whose fee anchor left the observation's block was accepted")
	}
}

// TestTronPlanningNetworkRequiresAPolicyDigest proves the digest is mandatory.
//
// It is what binds a plan to the policy it was quoted under, and the schema
// requires the sha256 form. Without this check the failure would arrive after a
// node round trip, as a fee-shape constraint violation.
func TestTronPlanningNetworkRequiresAPolicyDigest(t *testing.T) {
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
		if _, err := NewTronPlanningNetwork(
			uuid.New(), "0x2b6653dc", "trongrid", node, digest,
		); err == nil {
			t.Fatalf("%s digest (%q) was accepted", name, digest)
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
			// Base58check, deliberately mixed-case: a re-fold anywhere downstream
			// corrupts it into a string no arm can match.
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

// TestFeeQuoteRefusesAnUnstampedClock pins the contract that the caller supplies
// a DATABASE timestamp.
//
// ck_evm_sweep_native_plans_fee_quote_started_at requires
// fee_quote_started_at <= planned_at, and planned_at is clock_timestamp() at
// insert. The first draft of this planner stamped the quote with Go's time.Now(),
// which compares two unsynchronised clocks: any forward skew on the application
// host makes the CHECK fail — intermittently, and with an error naming a
// timestamp rather than a clock. The stamp now comes from
// loadPlanningDatabaseTime, and a zero value is refused so a caller that forgets
// cannot silently write one.
func TestFeeQuoteRefusesAnUnstampedClock(t *testing.T) {
	claim := tronPlanClaimFixture(1_000_000)
	network := tronPlanNetworkFixture(t)

	if _, err := quoteTronNativeFee(
		context.Background(), claim, network, time.Time{},
	); err == nil {
		t.Fatal("a fee quote was produced with no database timestamp")
	}
}
