package repositories_test

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// claimTreasuryPayout queues a fully funded native payout on the sweep's network and asks the payout lane for it.
func claimTreasuryPayout(t *testing.T, db *gorm.DB, asset outboundAssetFixture) (*evmoutbound.Execution, error) {
	t.Helper()
	revision := sweepScalar(t, db, `SELECT allowlist_revision FROM chain_asset_states WHERE chain_asset_id = ?`,
		asset.NativeAssetID)
	now := time.Now().UTC()
	amount := testutil.MustParseExactAmount("0.000000001")
	withdrawal := models.Withdrawal{
		ID: uuid.New(), BlockchainID: asset.BlockchainID, ChainAssetID: asset.NativeAssetID,
		AllowlistRevision: revision, Source: "treasury", Amount: amount, RawAmount: amount.String(),
		DestinationType:    models.WithdrawalDestinationAddress,
		DestinationAddress: "0x52908400098527886E0F7030069857D2E4169EE7",
		FeePolicy:          models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusQueued,
		MaxAttempts: 10, NextAttemptAt: &now, RequestedBy: "outage-payout",
	}
	if err := db.Omit(clause.Associations).Create(&withdrawal).Error; err != nil {
		t.Fatalf("create the payout: %v", err)
	}
	payouts, err := evmoutbound.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return payouts.ClaimForNetworks(t.Context(), "outage-payout-worker", time.Minute, []uuid.UUID{asset.BlockchainID})
}

func treasurySweepLanes(t *testing.T, fixture twoLegSigningFixture) int64 {
	t.Helper()
	return sweepScalar(t, fixture.db, `
		SELECT count(*) FROM active_evm_address_lanes
		 WHERE blockchain_id = ? AND address = ? AND owner_kind = 'sweep'`,
		fixture.asset.BlockchainID, sweepTreasuryAddress)
}

func sourceSweepLanes(t *testing.T, fixture twoLegSigningFixture) int64 {
	t.Helper()
	return sweepScalar(t, fixture.db, `
		SELECT count(*) FROM active_evm_address_lanes
		 WHERE blockchain_id = ? AND address = ? AND owner_kind = 'sweep' AND owner_id = ?`,
		fixture.asset.BlockchainID, strings.ToLower(*fixture.wallet.Address), fixture.item.ID)
}

// A plan's settled gas top-up holds the treasury no longer; the token leg's source stays held until it settles.
func TestASettledGasTopUpGivesTheTreasuryBackToPayouts(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	if treasury, source := treasurySweepLanes(t, fixture), sourceSweepLanes(t, fixture); treasury != 1 || source != 1 {
		t.Fatalf("before the top-up settles the plan holds treasury %d and source %d lanes, want both", treasury, source)
	}
	settleTwoLegGasTopUp(t, fixture)
	if treasury, source := treasurySweepLanes(t, fixture), sourceSweepLanes(t, fixture); treasury != 0 || source != 1 {
		t.Fatalf("after the top-up settles the plan holds treasury %d and source %d lanes, want the source's only",
			treasury, source)
	}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if claimed, err := claimTreasuryPayout(t, runtime, fixture.asset); err != nil || claimed == nil {
			t.Fatalf("a funded payout beside a settled top-up = %+v, %v; want it claimed", claimed, err)
		}
	})
}

// SWEEPS-04: a node outage longer than the whole budget spends none of it, and once the node is back the leg's exact
// bytes go out; the settled top-up already gave the treasury back, so payouts never waited on the sweep.
func TestANodeOutageNeitherStrandsATwoLegSweepNorBlocksPayouts(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)
	networks := []uuid.UUID{fixture.asset.BlockchainID}
	lease, err := fixture.store.ClaimPreparation(t.Context(), "outage-token-worker", time.Minute, networks)
	if err != nil || lease.Kind != "token_transfer" {
		t.Fatalf("claim the token leg: %+v %v", lease, err)
	}
	ageTwoLegPlanEvidence(t, fixture, 10*time.Minute)
	balances := &fakeERC20BalanceNode{
		chainID: big.NewInt(8453), tokenBalance: big.NewInt(2_000_000),
		nativeBalance: new(big.Int).SetUint64(1_000_000_000_000_000_000),
	}
	if _, _, err := fixture.erc20ObservationFixture.store.ObserveERC20Balances(t.Context(), fixture.item.ID,
		erc20ObservationNetwork(t, fixture.erc20ObservationFixture, "outage-token-rpc", balances)); err != nil {
		t.Fatalf("re-observe after the top-up: %v", err)
	}
	prepared, err := fixture.store.PrepareSignedAttempt(t.Context(), *lease,
		currentReferenceNonceObservation(t, fixture, *lease, 0))
	if err != nil {
		t.Fatalf("sign the token leg: %v", err)
	}
	// The connection drops mid-send: recorded ambiguous; the bytes never reached the network.
	err = fixture.store.BroadcastInitial(t.Context(), *prepared, 30*time.Second, time.Second,
		func(context.Context, []byte) (string, error) {
			return "", errors.New("read tcp: connection reset by peer")
		})
	if !errors.Is(err, evmsweep.ErrInitialBroadcastAmbiguous) {
		t.Fatalf("initial send = %v, want ambiguous", err)
	}
	caseState := func() (status string, attempts int64) {
		var row struct {
			Status   string `gorm:"column:status"`
			Attempts int64  `gorm:"column:attempt_count"`
		}
		if err := fixture.db.Raw(`SELECT status, attempt_count FROM evm_sweep_reconciliation_cases
			WHERE evm_sweep_leg_execution_id = ?`, prepared.ExecutionID).Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row.Status, row.Attempts
	}

	down := &recoveryNode{lookupErr: errors.New("provider down")}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := newRecoveryWorkerOver(t, runtime, fixture.asset, fixture.resolver, down, recoveryRetryDelay)
		for tick := 0; tick < 30; tick++ {
			time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
			if err := runReconciliation(worker); err != nil {
				t.Fatalf("outage tick %d: %v", tick, err)
			}
		}
	})
	if status, attempts := caseState(); status != "retry" || attempts != 0 || down.lookups < 21 || len(down.sent) != 0 {
		t.Fatalf("after %d unanswered lookups the case is %s with %d attempts spent and %d sends, "+
			"want a retry that spent nothing", down.lookups, status, attempts, len(down.sent))
	}
	if treasury := treasurySweepLanes(t, fixture); treasury != 0 {
		t.Fatalf("the treasury is held by %d sweep lanes during the outage", treasury)
	}

	up := &recoveryNode{pending: prepared.Nonce, canonicalNonce: prepared.Nonce, baseFee: big.NewInt(1)}
	time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
	runSweepLaneTask(t, newRecoveryWorkerOver(t, fixture.db, fixture.asset, fixture.resolver, up, time.Hour),
		"canonical-evm-sweep-reconciliation")
	if len(up.sent) != 1 || !bytes.Equal(up.sent[0], prepared.SignedTransactionBytes()) {
		t.Fatalf("sent %d times once the node was back, want the exact persisted bytes once", len(up.sent))
	}
	if status, _ := caseState(); status != "resolved" {
		t.Fatalf("the case is %s once the node took the bytes, want resolved", status)
	}
	if claimed, err := claimTreasuryPayout(t, fixture.db, fixture.asset); err != nil || claimed == nil {
		t.Fatalf("a funded payout beside the sweep = %+v, %v; want it claimed", claimed, err)
	}
}

// While the scanner cannot read the chain nothing claims a sweep reconciliation: the node is not asked, nothing spent.
func TestASweepReconciliationWaitsOutAnUnhealthyScanner(t *testing.T) {
	t.Parallel()
	fixture, prepared := driveSweepToReconciliation(t)
	testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints
		SET scanner_stale = true, last_error = 'evm_heads_unavailable', updated_at = clock_timestamp()
		WHERE blockchain_id = ?`, fixture.asset.BlockchainID)
	down := &recoveryNode{lookupErr: errors.New("provider down")}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := newRecoveryWorker(t, runtime, fixture, down)
		for tick := 0; tick < 5; tick++ {
			time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
			runSweepLaneTask(t, worker, "canonical-evm-sweep-reconciliation")
		}
	})
	fence := sweepScalar(t, fixture.db, `SELECT lease_fencing_token FROM evm_sweep_reconciliation_cases
		WHERE evm_sweep_leg_execution_id = ?`, prepared.ExecutionID)
	if down.lookups != 0 || fence != 0 {
		t.Fatalf("over an unhealthy scanner the node was asked %d times and the case claimed %d times", down.lookups,
			fence)
	}

	testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints
		SET scanner_stale = false, last_error = NULL, updated_at = clock_timestamp()
		WHERE blockchain_id = ?`, fixture.asset.BlockchainID)
	up := &recoveryNode{pending: prepared.Nonce}
	runSweepLaneTask(t, newRecoveryWorkerWithGrace(t, fixture.db, fixture, up, time.Hour),
		"canonical-evm-sweep-reconciliation")
	if len(up.sent) != 1 || sweepReconciliationState(t, fixture.db, prepared).CaseStatus != "resolved" {
		t.Fatalf("once the scanner healed the bytes went out %d times", len(up.sent))
	}
}

// A pending-nonce read that fails just before the resend sent nothing: the claim is refunded, unlike a drift.
func TestSweepRebroadcastFinalNonceReadFailureSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		read     func(nonce uint64) (uint64, error)
		code     string
		attempts int64
	}{
		"the read fails": {func(uint64) (uint64, error) { return 0, errors.New("rate limited") },
			"reconciliation_pre_send_failed", 0},
		"the nonce moved": {func(nonce uint64) (uint64, error) { return nonce + 1, nil },
			"reconciliation_nonce_ahead", 1},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, prepared := driveSweepToReconciliation(t)
			authorization := authorizeSweepRebroadcastForTest(t, fixture)
			sends := 0
			var outcome evmsweep.SweepReconciliationOutcome
			var err error
			testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				store, storeErr := evmsweep.NewExecutionStore(runtime, sweepPolicySet(t, fixture.asset), fixture.resolver)
				if storeErr != nil {
					t.Fatal(storeErr)
				}
				outcome, err = store.RebroadcastSweepReconciliation(
					t.Context(), authorization, 30*time.Second, time.Second, time.Second,
					func(context.Context, uuid.UUID, string) (uint64, error) { return tc.read(authorization.Nonce) },
					func(context.Context, evmsweep.SweepRebroadcastRequest) (string, error) {
						sends++
						return "", errors.New("send must never be authorized")
					})
			})
			if err != nil || outcome.Kind != evmsweep.SweepReconciliationRetryNoSend || sends != 0 {
				t.Fatalf("rebroadcast = %+v, %v with %d sends; want a retry that sent nothing", outcome, err, sends)
			}
			state := loadRecoveredSweep(t, fixture, prepared)
			if state.CaseStatus != "retry" || state.LastSafeCode == nil || *state.LastSafeCode != tc.code ||
				int64(state.CaseAttempts) != tc.attempts {
				t.Fatalf("the case is %+v, want a %s retry with %d attempts spent", state, tc.code, tc.attempts)
			}
			assertSweepRebroadcastAttempt(t, fixture.db, authorization, "rejected")
		})
	}
}
