package repositories_test

import (
	"context"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// SWEEPPACE-BURSTS-AND-HOLD: a skip whose node read below the ledger holds its wallet one quiet period, not as long as
// the wallet had been still, so a node's wrong zero on old money heals within the quiet period; a skip the node agreed
// with keeps the longer hold.
func TestASkipOnANodeReadingBelowTheLedgerHoldsOnlyTheQuietPeriod(t *testing.T) {
	policy := evmsweep.AssetPolicy{
		ChainID: 8453, AssetKey: "native", MinimumSweepAmount: "0.01", RetainAmount: "0",
		ObservationMaxAge:    evmsweep.MinimumObservationMaxAge,
		ReferenceMaxBlockGap: evmsweep.MinimumReferenceMaxBlockGap,
		ProviderQuoteMaxAge:  evmsweep.MinimumProviderQuoteMaxAge,
	}
	ledger := big.NewInt(5_000_000_000_000_000)
	for name, test := range map[string]struct {
		node    *big.Int
		outcome models.EVMSweepNativePlanOutcome
		items   int64
	}{
		"agreed":      {node: ledger, outcome: models.EVMSweepNativePlanOutcomeBelowThreshold, items: 2},
		"wrong zero":  {node: big.NewInt(0), outcome: models.EVMSweepNativePlanOutcomeZeroBalance, items: 3},
		"short a wei": {node: new(big.Int).Sub(ledger, big.NewInt(1)), outcome: models.EVMSweepNativePlanOutcomeBelowThreshold, items: 3},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fixture := newNativeFreshnessFixture(t, "0.005", policy)
			networks := []uuid.UUID{fixture.asset.BlockchainID}
			policies, err := evmsweep.NewPolicySet([]evmsweep.AssetPolicy{policy})
			if err != nil {
				t.Fatal(err)
			}
			plan := func(store *evmsweep.Store) {
				t.Helper()
				if _, err := store.CompleteFinishedSessions(ctx, networks); err != nil {
					t.Fatal(err)
				}
				if _, err := store.QueueSession(ctx, evmsweep.QueueSessionRequest{
					BlockchainID: fixture.asset.BlockchainID, ChainAssetID: fixture.asset.NativeAssetID,
					RequestToken: uuid.New(), CreatedBy: "skip-below-ledger-test",
				}); err != nil {
					t.Fatalf("queue a session: %v", err)
				}
				lease, err := store.ClaimPlanningForNetworks(ctx, "skip-below-ledger-planner", time.Minute, networks)
				if err != nil || lease == nil {
					t.Fatalf("claim planning: %v", err)
				}
				if _, err := store.AdvancePlanningPage(ctx, *lease, 10); err != nil {
					t.Fatalf("plan: %v", err)
				}
			}
			// The first item was enrolled before its deposit: a second session reads the wallet with the deposit old.
			testutil.MustExec(t, fixture.db, `UPDATE evm_sweep_items SET status = 'skipped',
				skip_reason_code = 'zero_balance', updated_at = clock_timestamp() WHERE id = ?`, fixture.item.ID)
			plan(fixture.store)
			var item models.EVMSweepItem
			if err := fixture.db.Where("deposit_wallet_id = ? AND status = 'queued'", fixture.wallet.ID).
				Take(&item).Error; err != nil {
				t.Fatalf("premise: the second session enrolled no item: %v", err)
			}
			time.Sleep(time.Second)
			fixture.item = item
			observation := observeNativePlanningBalance(t, fixture, test.node)
			skipped, _, err := fixture.store.PlanNativeLeg(ctx, item.ID, observation.ID,
				nativePlanningNetwork(t, fixture, "unused-skip-rpc", &fakeNativePlanningNode{}))
			if err != nil || skipped.Outcome != test.outcome {
				t.Fatalf("premise: the read of %s skipped as %q (%v), want %q", test.node, skipped.Outcome, err,
					test.outcome)
			}

			// A quiet period of 100 ms against a wallet still for a second when skipped.
			planner, err := evmsweep.NewStore(fixture.db, policies, evmsweep.WithBalanceSkipQuietPeriod(100*time.Millisecond))
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(400 * time.Millisecond)
			plan(planner)
			if got := sweepScalar(t, fixture.db, `SELECT count(*) FROM evm_sweep_items WHERE deposit_wallet_id = ?`,
				fixture.wallet.ID); got != test.items {
				t.Fatalf("a skip on a node read of %s against a ledger of %s left the wallet with %d items, want %d",
					test.node, ledger, got, test.items)
			}
		})
	}
}

// The same for a token: a node's token balance below the wallet's ledger holds its skip one quiet period.
func TestATokenSkipOnANodeReadingBelowTheLedgerHoldsOnlyTheQuietPeriod(t *testing.T) {
	policy := evmsweep.AssetPolicy{
		ChainID: 8453, AssetKey: "evm:erc20:" + erc20ObservationContract,
		MinimumSweepAmount: "1", RetainAmount: "0",
		ObservationMaxAge:    evmsweep.MinimumObservationMaxAge,
		ReferenceMaxBlockGap: evmsweep.MinimumReferenceMaxBlockGap,
		ProviderQuoteMaxAge:  evmsweep.MinimumProviderQuoteMaxAge,
	}
	ledger := big.NewInt(500_000)
	for name, test := range map[string]struct {
		node  *big.Int
		items int64
	}{
		"agreed":     {node: ledger, items: 2},
		"wrong zero": {node: big.NewInt(0), items: 3},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fixture := newERC20FreshnessFixture(t, "0.5", "1", policy)
			networks := []uuid.UUID{fixture.asset.BlockchainID}
			policies, err := evmsweep.NewPolicySet([]evmsweep.AssetPolicy{policy})
			if err != nil {
				t.Fatal(err)
			}
			plan := func(store *evmsweep.Store) {
				t.Helper()
				if _, err := store.CompleteFinishedSessions(ctx, networks); err != nil {
					t.Fatal(err)
				}
				if _, err := store.QueueSession(ctx, evmsweep.QueueSessionRequest{
					BlockchainID: fixture.asset.BlockchainID, ChainAssetID: fixture.asset.TokenAssetID,
					RequestToken: uuid.New(), CreatedBy: "skip-below-ledger-test",
				}); err != nil {
					t.Fatalf("queue a session: %v", err)
				}
				lease, err := store.ClaimPlanningForNetworks(ctx, "skip-below-ledger-planner", time.Minute, networks)
				if err != nil || lease == nil {
					t.Fatalf("claim planning: %v", err)
				}
				if _, err := store.AdvancePlanningPage(ctx, *lease, 10); err != nil {
					t.Fatalf("plan: %v", err)
				}
			}
			testutil.MustExec(t, fixture.db, `UPDATE evm_sweep_items SET status = 'skipped',
				skip_reason_code = 'zero_balance', updated_at = clock_timestamp() WHERE id = ?`, fixture.item.ID)
			plan(fixture.store)
			var item models.EVMSweepItem
			if err := fixture.db.Where("deposit_wallet_id = ? AND chain_asset_id = ? AND status = 'queued'",
				fixture.wallet.ID, fixture.asset.TokenAssetID).Take(&item).Error; err != nil {
				t.Fatalf("premise: the second session enrolled no item: %v", err)
			}
			time.Sleep(time.Second)
			fixture.item = item
			observation := observeERC20PlanningBalances(t, fixture, test.node,
				big.NewInt(1_000_000_000_000_000_000))
			skipped, _, _, err := fixture.store.PlanERC20Legs(ctx, item.ID, observation.ID,
				erc20PlanningNetwork(t, fixture, "unused-skip-rpc", &fakeERC20PlanningNode{}, erc20PlanningPolicy()))
			if err != nil || skipped.Outcome == models.EVMSweepERC20PlanOutcomeTransfer {
				t.Fatalf("premise: the read of %s planned %q (%v), want a skip", test.node, skipped.Outcome, err)
			}

			planner, err := evmsweep.NewStore(fixture.db, policies, evmsweep.WithBalanceSkipQuietPeriod(100*time.Millisecond))
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(400 * time.Millisecond)
			plan(planner)
			if got := sweepScalar(t, fixture.db, `SELECT count(*) FROM evm_sweep_items
				WHERE deposit_wallet_id = ? AND chain_asset_id = ?`, fixture.wallet.ID, fixture.asset.TokenAssetID); got != test.items {
				t.Fatalf("a token skip on a node read of %s against a ledger of %s left %d items, want %d",
					test.node, ledger, got, test.items)
			}
		})
	}
}
