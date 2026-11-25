package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/evmsweep"

	"github.com/google/uuid"
)

// An EVM leg cannot expire unsent, so one signed above the base fee would wedge its hold for good.
func TestTwoLegSweepTokenLegIsNotSignedAboveItsFeeCeiling(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)
	ageTwoLegPlanEvidence(t, fixture, 10*time.Minute)
	networks := []uuid.UUID{fixture.asset.BlockchainID}

	// A fresh funded observation, so every refusal below is for the fee ceiling alone.
	observeFundedTwoLegSource(t, fixture)
	lease, err := fixture.store.ClaimPreparation(
		t.Context(), "ceiling-wedge-worker", time.Minute, networks,
	)
	if err != nil || lease == nil || lease.Kind != "token_transfer" {
		t.Fatalf("claim the token leg: lease=%+v err=%v", lease, err)
	}
	ceiling := twoLegLegFeeCeiling(t, fixture, "token_transfer")

	observation := currentReferenceNonceObservation(t, fixture, *lease, 0)
	observation.HeadBaseFeeAtomic = new(big.Int).Add(ceiling, big.NewInt(1))
	if _, err := fixture.store.PrepareSignedAttempt(
		t.Context(), *lease, observation,
	); !errors.Is(err, evmsweep.ErrExecutionConflict) {
		t.Fatalf("the token leg signed against a base fee above its ceiling: %v", err)
	}
	observation.HeadBaseFeeAtomic = nil
	if _, err := fixture.store.PrepareSignedAttempt(
		t.Context(), *lease, observation,
	); !errors.Is(err, evmsweep.ErrExecutionConflict) {
		t.Fatalf("the token leg signed with no base fee reading at all: %v", err)
	}
	for _, table := range []string{
		"evm_sweep_signed_transaction_intents", "evm_sweep_nonce_allocations",
	} {
		if got := sweepScalar(t, fixture.db,
			"SELECT count(*) FROM "+table+" WHERE evm_sweep_leg_execution_id = ?",
			lease.ExecutionID,
		); got != 0 {
			t.Fatalf("a refused token leg left %d rows in %s", got, table)
		}
	}

	// At the ceiling the node still admits the bytes: the bound is inclusive.
	observation.HeadBaseFeeAtomic = new(big.Int).Set(ceiling)
	attempt, err := fixture.store.PrepareSignedAttempt(t.Context(), *lease, observation)
	if err != nil || attempt == nil || attempt.TxHash == "" {
		t.Fatalf("the token leg refused to sign at its own ceiling: attempt=%v err=%v",
			attempt, err)
	}
}

func TestATokenLegTheChainMovedPastGivesItsFeeHoldBack(t *testing.T) {
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)
	ageTwoLegPlanEvidence(t, fixture, 10*time.Minute)
	networks := []uuid.UUID{fixture.asset.BlockchainID}

	funded := &fakeERC20BalanceNode{
		chainID:       big.NewInt(8453),
		tokenBalance:  big.NewInt(2_000_000),
		nativeBalance: new(big.Int).SetUint64(1_000_000_000_000_000_000),
	}
	above := new(big.Int).Add(
		twoLegLegFeeCeiling(t, fixture, "token_transfer"), big.NewInt(1),
	)
	executionID := driveTokenLegToItsAttemptCeiling(t, fixture, funded, networks, above)

	released, err := evmsweep.TerminaliseExhaustedPreparation(
		t.Context(), fixture.db, "ceiling-wedge-worker", networks,
	)
	if err != nil {
		t.Fatalf("terminalise the leg the chain moved past: %v", err)
	}
	if released != executionID {
		t.Fatalf("terminalised %s, want %s", released, executionID)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE evm_sweep_item_id = ? AND status = 'released'
		   AND release_reason_code = 'preparation_attempts_exhausted'
	`, fixture.item.ID); got != 1 {
		t.Fatal("the fee hold was not released")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE id = ? AND status = 'skipped'
		   AND skip_reason_code = 'preparation_attempts_exhausted'
	`, fixture.item.ID); got != 1 {
		t.Fatal("the item did not leave the lane skipped")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM active_evm_address_lanes AS lane
		 WHERE lane.blockchain_id = ? AND lane.address = (
		     SELECT source_address FROM evm_sweep_items WHERE id = ?
		 )
	`, fixture.asset.BlockchainID, fixture.item.ID); got != 0 {
		t.Fatalf("the address is still named by %d active lanes", got)
	}
}

func TestAnIdleUnpreparableTickIsNotAnError(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	worker := newSweepWorkerOverNode(
		t, fixture.db, fixture.asset, &unobservableSweepNode{}, fixture.resolver,
	)
	if err := worker.ReleaseUnpreparableSweeps(context.Background()); err != nil {
		t.Fatalf("an idle unpreparable tick = %v, want nil", err)
	}
}

func observeFundedTwoLegSource(t *testing.T, fixture twoLegSigningFixture) {
	t.Helper()
	funded := &fakeERC20BalanceNode{
		chainID:       big.NewInt(8453),
		tokenBalance:  big.NewInt(2_000_000),
		nativeBalance: new(big.Int).SetUint64(1_000_000_000_000_000_000),
	}
	if _, _, err := fixture.erc20ObservationFixture.store.ObserveERC20Balances(
		t.Context(), fixture.item.ID,
		erc20ObservationNetwork(
			t, fixture.erc20ObservationFixture, "ceiling-wedge-rpc", funded,
		),
	); err != nil {
		t.Fatalf("re-observe the funded source: %v", err)
	}
}

// max_fee_per_gas for an EIP-1559 leg, gas_price for a legacy one.
func twoLegLegFeeCeiling(
	t *testing.T,
	fixture twoLegSigningFixture,
	kind string,
) *big.Int {
	t.Helper()
	var text string
	result := fixture.db.Raw(`
		SELECT CASE leg.fee_mode
		         WHEN 'eip1559' THEN leg.max_fee_per_gas_atomic
		         ELSE leg.legacy_gas_price_atomic
		       END::text
		  FROM evm_sweep_erc20_plan_legs AS leg
		 WHERE leg.erc20_plan_id = ? AND leg.kind = ?
	`, fixture.planID, kind).Scan(&text)
	if result.Error != nil || result.RowsAffected != 1 || text == "" {
		t.Fatalf("read the %s leg's fee ceiling: rows=%d err=%v",
			kind, result.RowsAffected, result.Error)
	}
	ceiling, ok := new(big.Int).SetString(text, 10)
	if !ok || ceiling.Sign() <= 0 {
		t.Fatalf("the %s leg's fee ceiling %q is not a positive integer", kind, text)
	}
	return ceiling
}
