package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type delayedNativeQuoteNode struct {
	*fakeNativePlanningNode
	delay time.Duration
}

func (node *delayedNativeQuoteNode) SuggestGasPrice(ctx context.Context) (*big.Int, error) {
	timer := time.NewTimer(node.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return node.fakeNativePlanningNode.SuggestGasPrice(ctx)
	}
}

func TestEVMSweepNativePlanningRejectsExpiredAndFutureObservationWithoutRPC(t *testing.T) {
	tests := []struct {
		name    string
		arrange func(*testing.T, nativeObservationFixture) models.EVMSweepBalanceObservation
		wantErr error
	}{
		{
			name: "database wall age",
			arrange: func(t *testing.T, fixture nativeObservationFixture) models.EVMSweepBalanceObservation {
				return insertNativeFreshnessObservation(
					t, fixture, fixture.block,
					databaseClock(t, fixture.db).Add(-evmsweep.DefaultObservationMaxAge-time.Second),
				)
			},
			wantErr: evmsweep.ErrPlanningEvidenceExpired,
		},
		{
			name: "future database timestamp",
			arrange: func(t *testing.T, fixture nativeObservationFixture) models.EVMSweepBalanceObservation {
				return insertNativeFreshnessObservation(
					t, fixture, fixture.block, databaseClock(t, fixture.db).Add(time.Minute),
				)
			},
			wantErr: evmsweep.ErrNativePlanStale,
		},
		{
			name: "canonical block gap",
			arrange: func(t *testing.T, fixture nativeObservationFixture) models.EVMSweepBalanceObservation {
				observation := insertNativeFreshnessObservation(
					t, fixture, fixture.block, databaseClock(t, fixture.db),
				)
				advanceNativeFreshnessReference(
					t, fixture, evmsweep.DefaultReferenceMaxBlockGap+1,
				)
				return observation
			},
			wantErr: evmsweep.ErrPlanningEvidenceExpired,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newNativeObservationFixture(t, "1")
			observation := testCase.arrange(t, fixture)
			node := &fakeNativePlanningNode{chainErr: errors.New("freshness rejection must not call RPC")}

			_, replayed, err := fixture.store.PlanNativeLeg(
				t.Context(), fixture.item.ID, observation.ID,
				nativePlanningNetwork(t, fixture, "unused-freshness-rpc", node),
			)
			if !errors.Is(err, testCase.wantErr) || replayed {
				t.Fatalf("native freshness rejection = replayed:%t err:%T %v, want %v",
					replayed, err, err, testCase.wantErr)
			}
			if node.chainCalls != 0 || node.headerCalls != 0 || node.estimateCalls != 0 ||
				node.gasPriceCalls != 0 || node.tipCalls != 0 {
				t.Fatalf("native freshness rejection called RPC = %+v", node)
			}
			assertNativePlanningRejectedWithoutMutation(t, fixture)
		})
	}
}

func TestEVMSweepNativePlanningExpiresSlowAndRetainedFeeQuotes(t *testing.T) {
	policy := evmsweep.AssetPolicy{
		ChainID: 8453, AssetKey: "native", MinimumSweepAmount: "0.01", RetainAmount: "0",
		ObservationMaxAge:    evmsweep.MinimumObservationMaxAge,
		ReferenceMaxBlockGap: evmsweep.MinimumReferenceMaxBlockGap,
		ProviderQuoteMaxAge:  evmsweep.MinimumProviderQuoteMaxAge,
	}

	t.Run("RPC duration", func(t *testing.T) {
		fixture := newNativeFreshnessFixture(t, "1", policy)
		observation := observeNativePlanningBalance(
			t, fixture, big.NewInt(1_000_000_000_000_000_000),
		)
		node := &delayedNativeQuoteNode{
			fakeNativePlanningNode: &fakeNativePlanningNode{
				chainID:     big.NewInt(8453),
				header:      &types.Header{Number: big.NewInt(observation.BlockPosition)},
				gasEstimate: 21_000, gasPrice: big.NewInt(2),
			},
			delay: evmsweep.MinimumProviderQuoteMaxAge + 100*time.Millisecond,
		}
		_, replayed, err := fixture.store.PlanNativeLeg(
			t.Context(), fixture.item.ID, observation.ID,
			nativePlanningNetwork(t, fixture, "slow-fee-rpc", node),
		)
		if !errors.Is(err, evmsweep.ErrPlanningEvidenceExpired) || replayed {
			t.Fatalf("slow native quote = replayed:%t err:%T %v", replayed, err, err)
		}
		assertNativePlanningRejectedWithoutMutation(t, fixture)
	})

	t.Run("retained replay", func(t *testing.T) {
		fixture := newNativeFreshnessFixture(t, "1", policy)
		observation := observeNativePlanningBalance(
			t, fixture, big.NewInt(1_000_000_000_000_000_000),
		)
		first, replayed, err := fixture.store.PlanNativeLeg(
			t.Context(), fixture.item.ID, observation.ID,
			nativePlanningNetwork(t, fixture, "fresh-fee-rpc", &fakeNativePlanningNode{
				chainID:     big.NewInt(8453),
				header:      &types.Header{Number: big.NewInt(observation.BlockPosition)},
				gasEstimate: 21_000, gasPrice: big.NewInt(2),
			}),
		)
		if err != nil || replayed || first.PlanGeneration != 1 || first.FeeQuoteStartedAt == nil {
			var persisted []models.EVMSweepNativePlan
			_ = fixture.db.Where("evm_sweep_item_id = ?", fixture.item.ID).Find(&persisted).Error
			t.Fatalf("initial native freshness plan = %+v replayed:%t err:%v persisted:%+v",
				first, replayed, err, persisted)
		}
		ageSweepEvidence(t, fixture.db, "evm_sweep_native_plans", first.ID,
			evmsweep.MinimumProviderQuoteMaxAge+time.Second, "planned_at", "fee_quote_started_at")

		replayNode := &fakeNativePlanningNode{chainErr: errors.New("expired replay must not call RPC")}
		_, replayed, err = fixture.store.PlanNativeLeg(
			t.Context(), fixture.item.ID, observation.ID,
			nativePlanningNetwork(t, fixture, "unused-expired-rpc", replayNode),
		)
		if !errors.Is(err, evmsweep.ErrPlanningEvidenceExpired) || replayed {
			t.Fatalf("expired native replay = replayed:%t err:%T %v", replayed, err, err)
		}
		if replayNode.chainCalls != 0 || replayNode.headerCalls != 0 ||
			replayNode.estimateCalls != 0 || replayNode.gasPriceCalls != 0 || replayNode.tipCalls != 0 {
			t.Fatalf("expired native replay called RPC = %+v", replayNode)
		}
		if count := nativePlanningPlanCount(t, fixture); count != 1 {
			t.Fatalf("expired native replay plan count = %d", count)
		}
	})
}

func TestEVMSweepNativePlanningSerializesSecondGeneration(t *testing.T) {
	fixture := newNativeObservationFixture(t, "1")
	firstObservation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	firstPlan, replayed, err := fixture.store.PlanNativeLeg(
		t.Context(), fixture.item.ID, firstObservation.ID,
		nativePlanningNetwork(t, fixture, "first-generation-rpc", &fakeNativePlanningNode{
			chainID:     big.NewInt(8453),
			header:      &types.Header{Number: big.NewInt(firstObservation.BlockPosition)},
			gasEstimate: 21_000, gasPrice: big.NewInt(2),
		}),
	)
	if err != nil || replayed || firstPlan.PlanGeneration != 1 {
		var persisted []models.EVMSweepNativePlan
		_ = fixture.db.Where("evm_sweep_item_id = ?", fixture.item.ID).Find(&persisted).Error
		t.Fatalf("first native generation = %+v replayed:%t err:%v persisted:%+v",
			firstPlan, replayed, err, persisted)
	}

	result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("id = ?", fixture.checkpoint.ID).
		Updates(map[string]any{"version": gorm.Expr("version + 1"), "updated_at": databaseClock(t, fixture.db)})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("advance same-block checkpoint: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	replayedObservation, observationReplay, err := fixture.store.ObserveNativeBalance(
		t.Context(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "same-block-rpc", &fakeNativeBalanceNode{
			chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
			wantHash: common.HexToHash(firstObservation.BlockHash),
		}),
	)
	if err != nil || !observationReplay || replayedObservation.ID != firstObservation.ID ||
		!replayedObservation.ObservedAt.Equal(firstObservation.ObservedAt) {
		t.Fatalf("same-block native observation = %+v replayed:%t err:%v",
			replayedObservation, observationReplay, err)
	}

	secondBlock := advanceNativeFreshnessReference(t, fixture, 1)
	secondObservation, observationReplay, err := fixture.store.ObserveNativeBalance(
		t.Context(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "second-balance-rpc", &fakeNativeBalanceNode{
			chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
			wantHash: common.HexToHash(*secondBlock.BlockHash),
		}),
	)
	if err != nil || observationReplay || secondObservation.ID == firstObservation.ID ||
		secondObservation.BlockID != secondBlock.ID {
		t.Fatalf("second native observation = %+v replayed:%t err:%v",
			secondObservation, observationReplay, err)
	}

	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	hook := func() {
		ready <- struct{}{}
		<-release
	}
	networks := make([]evmsweep.NativePlanningNetwork, 0, 2)
	for range 2 {
		networks = append(networks, nativePlanningNetwork(
			t, fixture, "second-generation-rpc", &hookedNativePlanningNode{
				fakeNativePlanningNode: &fakeNativePlanningNode{
					chainID:     big.NewInt(8453),
					header:      &types.Header{Number: big.NewInt(secondObservation.BlockPosition)},
					gasEstimate: 21_000, gasPrice: big.NewInt(2),
				},
				beforeEstimate: hook,
			},
		))
	}
	type planResult struct {
		plan     models.EVMSweepNativePlan
		replayed bool
		err      error
	}
	results := make(chan planResult, 2)
	for _, network := range networks {
		network := network
		go func() {
			plan, wasReplay, planErr := fixture.store.PlanNativeLeg(
				t.Context(), fixture.item.ID, secondObservation.ID, network,
			)
			results <- planResult{plan: plan, replayed: wasReplay, err: planErr}
		}()
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for range 2 {
		select {
		case <-ready:
		case <-timer.C:
			close(release)
			t.Fatal("second-generation native planners did not both reach gas estimation")
		}
	}
	close(release)

	var created, replays int
	var secondPlanID uuid.UUID
	for range 2 {
		outcome := <-results
		if outcome.err != nil || outcome.plan.PlanGeneration != 2 {
			t.Fatalf("second native generation = %+v replayed:%t err:%v",
				outcome.plan, outcome.replayed, outcome.err)
		}
		if outcome.replayed {
			replays++
		} else {
			created++
		}
		if secondPlanID == uuid.Nil {
			secondPlanID = outcome.plan.ID
		} else if outcome.plan.ID != secondPlanID {
			t.Fatalf("second native generation IDs = %s / %s", secondPlanID, outcome.plan.ID)
		}
	}
	if created != 1 || replays != 1 || secondPlanID == firstPlan.ID {
		t.Fatalf("second native generation created/replayed/id = %d/%d/%s", created, replays, secondPlanID)
	}
	var plans []models.EVMSweepNativePlan
	if err := fixture.db.Where("evm_sweep_item_id = ?", fixture.item.ID).
		Order("plan_generation").Find(&plans).Error; err != nil {
		t.Fatal(err)
	}
	if len(plans) != 2 || plans[0].ID != firstPlan.ID || plans[0].PlanGeneration != 1 ||
		plans[1].ID != secondPlanID || plans[1].PlanGeneration != 2 {
		t.Fatalf("retained native generations = %+v", plans)
	}
}

func TestEVMSweepNativeSkipHasNoExpiringQuote(t *testing.T) {
	policy := evmsweep.AssetPolicy{
		ChainID: 8453, AssetKey: "native", MinimumSweepAmount: "0.01", RetainAmount: "0",
		ObservationMaxAge:    evmsweep.MinimumObservationMaxAge,
		ReferenceMaxBlockGap: evmsweep.MinimumReferenceMaxBlockGap,
		ProviderQuoteMaxAge:  evmsweep.MinimumProviderQuoteMaxAge,
	}
	fixture := newNativeFreshnessFixture(t, "0.01", policy)
	observation := observeNativePlanningBalance(t, fixture, big.NewInt(10_000_000_000_000_000))
	first, replayed, err := fixture.store.PlanNativeLeg(
		t.Context(), fixture.item.ID, observation.ID,
		nativePlanningNetwork(t, fixture, "unused-skip-rpc", &fakeNativePlanningNode{}),
	)
	if err != nil || replayed || first.PlanGeneration != 1 || first.FeeQuoteStartedAt != nil ||
		first.Outcome != models.EVMSweepNativePlanOutcomeBelowThreshold {
		t.Fatalf("native freshness skip = %+v replayed:%t err:%v", first, replayed, err)
	}
	ageSweepEvidence(t, fixture.db, "evm_sweep_native_plans", first.ID,
		evmsweep.MinimumProviderQuoteMaxAge+time.Second, "planned_at", "fee_quote_started_at")
	replayNode := &fakeNativePlanningNode{chainErr: errors.New("skip replay must not call RPC")}
	second, replayed, err := fixture.store.PlanNativeLeg(
		t.Context(), fixture.item.ID, observation.ID,
		nativePlanningNetwork(t, fixture, "unused-skip-replay-rpc", replayNode),
	)
	if err != nil || !replayed || second.ID != first.ID || second.FeeQuoteStartedAt != nil {
		t.Fatalf("native skip replay = %+v replayed:%t err:%v", second, replayed, err)
	}
}

func newNativeFreshnessFixture(
	t *testing.T,
	confirmedAmount string,
	policy evmsweep.AssetPolicy,
) nativeObservationFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	asset := seedOutboundAssetFixture(t, db)
	wallet := newSweepDepositWallet(t, db, asset)
	ensureSweepFixtureEnabled(t, db, asset)
	policies, err := evmsweep.NewPolicySet([]evmsweep.AssetPolicy{policy})
	if err != nil {
		t.Fatal(err)
	}
	store, err := evmsweep.NewStore(db, policies)
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.QueueSession(t.Context(), evmsweep.QueueSessionRequest{
		ProjectID: outboundDefaultProjectID, BlockchainID: asset.BlockchainID,
		ChainAssetID: asset.NativeAssetID, RequestToken: uuid.New(), CreatedBy: "native-freshness-test",
	})
	if err != nil {
		t.Fatalf("queue native freshness session: %v", err)
	}
	lease, err := store.ClaimPlanningForNetworks(
		t.Context(), "native-freshness-planner", time.Minute, []uuid.UUID{asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("claim native freshness session: %v", err)
	}
	page, err := store.AdvancePlanningPage(t.Context(), *lease, 10)
	if err != nil || !page.Completed || page.Enrolled != 1 {
		t.Fatalf("enroll native freshness item = %+v err:%v", page, err)
	}
	var item models.EVMSweepItem
	if err := db.Where("session_id = ? AND status = 'queued'", session.ID).Take(&item).Error; err != nil {
		t.Fatal(err)
	}
	var checkpoint models.ChainSyncCheckpoint
	if err := db.Where("blockchain_id = ? AND stream = ?", asset.BlockchainID, "live:evm:canonical:v1").
		Take(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	var block models.ChainBlock
	if checkpoint.LastBlockID == nil || db.Where("id = ?", checkpoint.LastBlockID).Take(&block).Error != nil {
		t.Fatal("load native freshness block")
	}
	policyID := seedNativeObservationPolicy(t, db, asset.BlockchainID)
	confirmedRaw := seedNativeObservationEffect(t, db, asset, wallet, block, policyID, confirmedAmount)
	return nativeObservationFixture{
		db: db, asset: asset, store: store, item: item, wallet: wallet,
		checkpoint: checkpoint, block: block, policyID: policyID, confirmedRaw: confirmedRaw,
	}
}

func insertNativeFreshnessObservation(
	t *testing.T,
	fixture nativeObservationFixture,
	block models.ChainBlock,
	observedAt time.Time,
) models.EVMSweepBalanceObservation {
	t.Helper()
	var checkpoint models.ChainSyncCheckpoint
	if err := fixture.db.First(&checkpoint, "id = ?", fixture.checkpoint.ID).Error; err != nil {
		t.Fatal(err)
	}
	atomic := testutil.MustParseExactAmount(fixture.confirmedRaw)
	observation := models.EVMSweepBalanceObservation{
		ID: uuid.New(), EVMSweepItemID: fixture.item.ID,
		BlockchainID: fixture.asset.BlockchainID,
		CheckpointID: checkpoint.ID, CheckpointVersion: checkpoint.Version,
		ConfirmationPolicyID: fixture.policyID, ConfirmationPolicyVersion: 1,
		BlockID: block.ID, BlockPosition: block.Position, BlockHash: *block.BlockHash,
		SourceAddress: fixture.item.SourceAddress, EIP155ChainID: eip155Fence(8453),
		Provider: "freshness-rpc", ConfirmedEffectsBalanceAtomic: atomic,
		NodeBalanceAtomic: atomic, ObservedAt: observedAt.UTC().Truncate(time.Microsecond),
	}
	if err := fixture.db.Omit(clause.Associations).Create(&observation).Error; err != nil {
		t.Fatalf("insert native freshness observation: %v", err)
	}
	return observation
}

func advanceNativeFreshnessReference(
	t *testing.T,
	fixture nativeObservationFixture,
	delta int64,
) models.ChainBlock {
	t.Helper()
	position := fixture.block.Position + delta
	hash := fmt.Sprintf("0x%064x", position+10_000)
	now := databaseClock(t, fixture.db)
	block := models.ChainBlock{
		ID: uuid.New(), BlockchainID: fixture.asset.BlockchainID, Position: position,
		BlockHash: &hash, ParentHash: fixture.block.BlockHash,
		Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityConfirmed,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
	}
	if err := fixture.db.Omit(clause.Associations).Create(&block).Error; err != nil {
		t.Fatalf("create advanced native freshness block: %v", err)
	}
	result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("id = ?", fixture.checkpoint.ID).
		Updates(map[string]any{
			"version": gorm.Expr("version + 1"), "next_position": position + 1,
			"last_block_id": block.ID, "last_block_hash": hash,
			"observed_position": position, "observed_hash": hash,
			"node_heads_observed_at": now, "last_successful_scan_at": now, "updated_at": now,
		})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("advance native freshness checkpoint: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	return block
}

// ageSweepEvidence moves a frozen row's database-stamped times back by `by`.
//
// Freshness is judged against clock_timestamp() (rule 3), so a test that wants
// a quote or an observation to be too old used to sleep until the database
// clock caught up — the recorded flake. Plans and observations are immutable by
// trigger, so the row is aged with the table's user triggers off; nothing else
// about the row changes, and every CHECK still holds because the columns move
// together.
func ageSweepEvidence(
	t *testing.T, db *gorm.DB, table string, id uuid.UUID, by time.Duration, columns ...string,
) {
	t.Helper()
	interval := fmt.Sprintf("%d microseconds", by.Microseconds())
	assignments := make([]string, 0, len(columns))
	for _, column := range columns {
		assignments = append(assignments, column+" = "+column+" - '"+interval+"'::interval")
	}
	testutil.WithTriggersDisabled(t, db, table, func(tx *gorm.DB) {
		result := tx.Exec("UPDATE "+table+" SET "+strings.Join(assignments, ", ")+" WHERE id = ?", id)
		if result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("age %s row %s: rows=%d err=%v", table, id, result.RowsAffected, result.Error)
		}
	})
}

func databaseClock(t *testing.T, db *gorm.DB) time.Time {
	t.Helper()
	var row struct {
		Now time.Time `gorm:"column:now"`
	}
	result := db.Raw(`SELECT clock_timestamp() AS now`).Scan(&row)
	if result.Error != nil || result.RowsAffected != 1 || row.Now.IsZero() {
		t.Fatalf("read PostgreSQL clock: rows=%d now=%s err=%v", result.RowsAffected, row.Now, result.Error)
	}
	return row.Now.UTC()
}
