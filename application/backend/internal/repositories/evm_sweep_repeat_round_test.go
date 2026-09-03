package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/confirmationworker"
	"fiatless/internal/evmsweep"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The acceptance fixtures for U4's first two blockers: a settled item becomes
// terminal, and the active lane is keyed per asset.
//
// Both defects had the same shape and the same reason for surviving. Settlement
// left a successfully swept item in 'reserved' forever, and
// uq_evm_sweep_items_active_lane — keyed on (blockchain, address) with no asset
// — then kept that address out of every later session for EVERY asset. So an
// address swept once, ever, and each further deposit to it was enrolled as a
// terminal `address_lane_busy` skip. Nothing errored; the lane kept ticking and
// kept reporting success.
//
// The repeatability test that existed reopened the lane by hand-writing
// `status = 'skipped'` on the item, which is why neither was caught: it proved
// the SESSION can finish, never that a SETTLED sweep releases its address.

const (
	sweepRoundOnePrincipalAtomic = "500000000000000000" // 0.5
	sweepRoundTwoPrincipalAtomic = "89979000000000000"  // 0.089979
	sweepRoundFeeAtomic          = "21000000000000"     // 0.000021
)

// settleFirstSweepRound drives one native sweep from enrolment to settled
// through the real settlement and confirmation runtimes, and leaves the
// canonical reference one block ahead so a second round has somewhere to land.
func settleFirstSweepRound(
	t *testing.T,
) (preparedFixture, evmsweep.PreparedSweepAttempt, models.ChainBlock) {
	t.Helper()
	fixture, prepared := seedBroadcastSweep(t)
	return fixture, prepared, finishNativeSweepRound(t, fixture, prepared)
}

// finishNativeSweepRound writes, confirms and settles the canonical evidence for
// one broadcast native sweep, and returns the block the confirmed reference sits
// on afterwards.
func finishNativeSweepRound(
	t *testing.T,
	fixture preparedFixture,
	prepared evmsweep.PreparedSweepAttempt,
) models.ChainBlock {
	t.Helper()
	writeSweepCanonicalTransfer(
		t, fixture, prepared.TxHash, sweepRoundOnePrincipalAtomic, sweepRoundFeeAtomic,
	)
	if _, err := settleSweepOnce(t, fixture); err != nil {
		t.Fatalf("link the first round's canonical transfer: %v", err)
	}

	// One block forward, not two: this both confirms the first round and leaves
	// the confirmed reference pointing at a real block, which the second round's
	// balance observation needs. advanceConfirmationCheckpoint alone moves
	// next_position past every block that exists and the next observation then
	// fails as ErrCheckpointUnavailable.
	next := advanceNativeFreshnessReference(t, fixture.nativeObservationFixture, 1)
	processor, err := confirmationworker.NewProcessor(
		fixture.db, "repeat-round-confirmation-worker",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(
		context.Background(), fixture.asset.BlockchainID, confirmationTestStream,
	); err != nil {
		t.Fatalf("confirm the first round's transfer: %v", err)
	}

	settled, err := settleSweepOnce(t, fixture)
	if err != nil {
		t.Fatalf("settle the first round: %v", err)
	}
	if !settled.Settled || !settled.ItemSettled {
		t.Fatalf("first round result = %+v, want the leg settled and the item closed",
			settled)
	}
	adoptSweepAllowlistRevision(t, fixture.db, fixture.asset, 2)
	return next
}

// adoptSweepAllowlistRevision moves the asset states, the scanner checkpoint and
// every open sweep session onto the revision writeSweepCanonicalNativeTransfer
// publishes.
//
// Publishing a revision without adopting it is a chain-wide outage rather than a
// no-op, and it is silent in both directions:
//
//   - QueueSession and ClaimPreparation both require an asset state whose
//     allowlist_revision equals the newest ACTIVATED revision, so the moment
//     revision 2 exists every session request and every preparation claim on
//     that chain is refused as policy drift; and
//   - openSweepSessions treats policy drift as an ordinary "not sweepable right
//     now" and swallows it, so the lane simply stops opening rounds.
//
// Sessions move too, because a session pinned to the superseded revision can
// never claim preparation again — its own plans and holds would be stranded.
func adoptSweepAllowlistRevision(
	t *testing.T,
	db *gorm.DB,
	asset outboundAssetFixture,
	revision int64,
) {
	t.Helper()
	for _, statement := range []string{
		`UPDATE chain_asset_states SET allowlist_revision = ?,
		        updated_at = clock_timestamp() WHERE blockchain_id = ?`,
		`UPDATE chain_sync_checkpoints SET allowlist_revision = ?,
		        version = version + 1, updated_at = clock_timestamp()
		  WHERE blockchain_id = ?`,
		`UPDATE evm_sweep_sessions SET allowlist_revision = ?,
		        updated_at = clock_timestamp()
		  WHERE blockchain_id = ? AND status IN ('queued','planning','planned')
		    AND completed_at IS NULL`,
	} {
		if err := db.Exec(statement, revision, asset.BlockchainID).Error; err != nil {
			t.Fatalf("adopt allowlist revision %d: %v", revision, err)
		}
	}
}

// TestEVMSweepSettledItemFreesItsAddressForTheNextRound is the repeatability
// proof the lane never had: the SAME wallet is swept twice, end to end.
//
// Every assertion below fails against the pre-migration-71 lane, and they fail
// in the order the defect unfolds: the item never leaves 'reserved', so the
// address never leaves active_evm_address_lanes, so the second round enrols it
// as `address_lane_busy` instead of 'queued', so no plan, no hold, no lease, no
// second sweep.
func TestEVMSweepSettledItemFreesItsAddressForTheNextRound(t *testing.T) {
	fixture, first, secondBlock := settleFirstSweepRound(t)
	networks := []uuid.UUID{fixture.asset.BlockchainID}
	source := strings.ToLower(*fixture.wallet.Address)

	// 1. The item is terminal, and it is terminal BECAUSE its hold is consumed.
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_items WHERE id = ? AND status = 'settled'
		  AND skip_reason_code IS NULL
	`, fixture.item.ID); got != 1 {
		t.Fatal("a fully settled sweep left its item outside the terminal status")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE id = ? AND status = 'consumed'
	`, fixture.reservation.ID); got != 1 {
		t.Fatal("the settled item's fee hold is not consumed")
	}

	// 2. The address is out of the signing mutex. This is the view
	// validate_new_evm_sweep_fee_reservation consults, so an address still named
	// here cannot be reserved by anything.
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM active_evm_address_lanes
		 WHERE blockchain_id = ? AND address = ?
	`, fixture.asset.BlockchainID, source); got != 0 {
		t.Fatal("a settled sweep still occupies its address lane")
	}

	// 3. The round closes and the lane opens the next one.
	store, err := evmsweep.NewStore(fixture.db, sweepPolicySet(t, fixture.asset))
	if err != nil {
		t.Fatal(err)
	}
	completed, err := store.CompleteFinishedSessions(context.Background(), networks)
	if err != nil || completed < 1 {
		t.Fatalf("completed %d finished sessions (err=%v), want at least 1",
			completed, err)
	}
	if err := store.QueueDueEVMSessions(
		context.Background(), "repeat-round-lane", networks); err != nil {
		t.Fatalf("the session tick failed after a settled round: %v", err)
	}
	planSweepSession(t, store, fixture.asset, "repeat-round-planner")

	// 4. The same wallet is enrolled again, QUEUED — not written off as
	// address_lane_busy, which is what the old lane key produced here.
	var second models.EVMSweepItem
	if err := fixture.db.Where(
		"deposit_wallet_id = ? AND chain_asset_id = ? AND id <> ?",
		fixture.wallet.ID, fixture.asset.NativeAssetID, fixture.item.ID,
	).Take(&second).Error; err != nil {
		t.Fatalf("the settled wallet was not enrolled in a second round: %v", err)
	}
	if second.Status != models.EVMSweepItemStatusQueued ||
		second.SkipReasonCode != nil {
		t.Fatalf("second-round item = status %s reason %q, want queued with no reason",
			second.Status, sweepSkipReason(second))
	}

	// 5. And it really sweeps: observation, plan, hold, lease, signed bytes,
	// broadcast, canonical confirmation, settlement — the whole lane a second
	// time, from the address the first sweep emptied.
	secondPrepared := sweepSecondRound(t, fixture, second, secondBlock)
	if secondPrepared.TxHash == first.TxHash {
		t.Fatal("the second round produced the first round's transaction")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_items WHERE id = ? AND status = 'settled'
	`, second.ID); got != 1 {
		t.Fatal("the second sweep of the same wallet did not close its item")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*)
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_items AS item ON item.id = execution.evm_sweep_item_id
		 WHERE item.deposit_wallet_id = ? AND execution.status = 'settled'
	`, fixture.wallet.ID); got != 2 {
		t.Fatalf("settled legs for this wallet = %d, want 2 — two successful sweeps "+
			"from one wallet is the property this whole fixture exists for", got)
	}
}

// sweepSecondRound takes an already-enrolled second-round item all the way to
// settled, and returns the attempt it signed.
func sweepSecondRound(
	t *testing.T,
	fixture preparedFixture,
	item models.EVMSweepItem,
	block models.ChainBlock,
) evmsweep.PreparedSweepAttempt {
	t.Helper()
	node := &fakeNativeBalanceNode{
		chainID: big.NewInt(8453),
		balance: new(big.Int).SetUint64(1_000_000_000_000_000_000),
	}
	planning, err := evmsweep.NewStore(fixture.db, sweepPolicySet(t, fixture.asset))
	if err != nil {
		t.Fatal(err)
	}
	observation, _, err := planning.ObserveNativeBalance(
		context.Background(), item.ID,
		nativeObservationNetwork(t, fixture.nativeObservationFixture, "primary-rpc", node),
	)
	if err != nil {
		t.Fatalf("observe the second round's balance: %v", err)
	}

	plan := newSecondRoundNativePlan(t, fixture, item, observation, block)
	if err := fixture.db.Omit(clause.Associations).Create(&plan).Error; err != nil {
		t.Fatalf("seed the second round's plan: %v", err)
	}
	amount, err := ledger.ExactAmountFromAtomic(plan.MaximumFeeAtomic.Coefficient(), 18)
	if err != nil {
		t.Fatal(err)
	}
	reservation := newMigration25Reservation(
		item, fixture.account, amount, &plan.ID, nil, plan.PlanGeneration,
	)
	// The fee hold is the money-path gate the first round's item used to hold
	// shut: validate_new_evm_sweep_fee_reservation takes the address lane lock
	// and refuses with 40001 while active_evm_address_lanes still names it.
	if err := reserveMigration25(
		fixture.db, item.SessionID, item.ID, reservation,
	); err != nil {
		t.Fatalf("hold the second round's fee at an address the first round swept: %v", err)
	}

	lease, err := fixture.store.ClaimPreparation(
		t.Context(), "repeat-round-worker", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("claim the second round's preparation: %v", err)
	}
	if lease.ItemID != item.ID {
		t.Fatalf("claimed item %s, want the second round's %s", lease.ItemID, item.ID)
	}
	prepared, err := fixture.store.PrepareSignedAttempt(
		t.Context(), *lease, nativeNonceObservation(t, fixture.db, *lease, 1),
	)
	if err != nil {
		t.Fatalf("sign the second round: %v", err)
	}
	if err := fixture.store.BroadcastInitial(
		t.Context(), *prepared, 30*time.Second, time.Second,
		func(context.Context, []byte) (string, error) { return prepared.TxHash, nil },
	); err != nil {
		t.Fatalf("broadcast the second round: %v", err)
	}

	writeSweepCanonicalTransferAtBlock(
		t, fixture, block, prepared.TxHash,
		sweepRoundTwoPrincipalAtomic, sweepRoundFeeAtomic,
	)
	if _, err := settleSweepOnce(t, fixture); err != nil {
		t.Fatalf("link the second round's canonical transfer: %v", err)
	}
	advanceNativeFreshnessReference(t, fixture.nativeObservationFixture, 2)
	processor, err := confirmationworker.NewProcessor(
		fixture.db, "repeat-round-two-confirmation-worker",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(
		context.Background(), fixture.asset.BlockchainID, confirmationTestStream,
	); err != nil && !errors.Is(err, confirmationworker.ErrNoTransaction) {
		t.Fatalf("confirm the second round's transfer: %v", err)
	}
	settled, err := settleSweepOnce(t, fixture)
	if err != nil {
		t.Fatalf("settle the second round: %v", err)
	}
	if !settled.Settled || !settled.ItemSettled {
		t.Fatalf("second round result = %+v, want the leg settled and the item closed",
			settled)
	}
	return *prepared
}

// newSecondRoundNativePlan is the first round's plan shape at the second round's
// item, observation and block, scaled to what the address actually still holds
// after the first sweep took 0.5 ETH out of it.
func newSecondRoundNativePlan(
	t *testing.T,
	fixture preparedFixture,
	item models.EVMSweepItem,
	observation models.EVMSweepBalanceObservation,
	block models.ChainBlock,
) models.EVMSweepNativePlan {
	t.Helper()
	plannedAt := databaseClock(t, fixture.db)
	quoteStartedAt := plannedAt.Add(-time.Second)
	return models.EVMSweepNativePlan{
		ID: uuid.New(), EVMSweepItemID: item.ID,
		BalanceObservationID: observation.ID,
		BlockchainID:         fixture.asset.BlockchainID,
		ChainAssetID:         fixture.asset.NativeAssetID,
		Outcome:              models.EVMSweepNativePlanOutcomeTransfer,
		SourceAddress:        strings.ToLower(*fixture.wallet.Address),
		DestinationAddress:   sweepTreasuryAddress,
		EIP155ChainID:        eip155Fence(8453),
		SweepPolicyDigest:    fixture.session.SweepPolicyDigest,
		// ceiling = retain + maximum fee + amount, which the schema checks.
		BalanceCeilingAtomic:     testutil.MustParseExactAmount("100000000000000000"),
		MinimumSweepAmountAtomic: testutil.MustParseExactAmount("10000000000000000"),
		RetainAmountAtomic:       testutil.MustParseExactAmount("10000000000000000"),
		FeePolicy:                "normal", FeeMode: models.EVMSweepFeeModeLegacy,
		FeePolicyDigest:          "sha256:" + strings.Repeat("a", 64),
		FeeProvider:              "primary-rpc",
		FeeObservedBlockPosition: block.Position,
		FeeObservedBlockHash:     strings.ToLower(*block.BlockHash),
		FeeObservedBaseFeeAtomic: ledger.ExactAmount{},
		GasLimit:                 21000,
		LegacyGasPriceAtomic:     testutil.MustParseExactAmount("1000000000"),
		MaxPriorityFeeAtomic:     ledger.ExactAmount{},
		MaxFeePerGasAtomic:       ledger.ExactAmount{},
		MaximumFeeAtomic:         testutil.MustParseExactAmount(sweepRoundFeeAtomic),
		AmountAtomic:             testutil.MustParseExactAmount(sweepRoundTwoPrincipalAtomic),
		PlanGeneration:           1,
		FeeQuoteStartedAt:        &quoteStartedAt,
		PlannedAt:                plannedAt,
	}
}

// TestEVMSweepSettledItemIsTerminalAndNeedsItsConsumedHold pins both halves of
// the new item transition directly at the database, because the Go writer is
// only one of the callers a schema has to survive.
func TestEVMSweepSettledItemIsTerminalAndNeedsItsConsumedHold(t *testing.T) {
	fixture := newPreparedNativeFixture(t)

	// While the hold is still active — money in flight — the item may not settle.
	// Without this rule any writer could free the address lane mid-flight and a
	// second session would plan the same address while the first is landing.
	requireSweepDatabaseRefusal(t, fixture.db.Exec(`
		UPDATE evm_sweep_items SET status = 'settled', updated_at = clock_timestamp()
		 WHERE id = ?
	`, fixture.item.ID).Error,
		"55000", "may only settle once its fee hold is consumed")

	settled, _, _ := settleFirstSweepRound(t)
	// A settled item is spent evidence: a later session may already have enrolled
	// the same address for the same asset.
	requireSweepDatabaseRefusal(t, settled.db.Exec(`
		UPDATE evm_sweep_items SET status = 'queued', updated_at = clock_timestamp()
		 WHERE id = ?
	`, settled.item.ID).Error,
		"55000", "terminal EVM sweep items are immutable")
}

// TestEVMSweepSettledItemSurvivesAnOrphanAndAReappearance covers the last
// acceptance case: a reorg of an already-settled sweep.
//
// The hold is consumed and the fee really was paid, so neither un-consumes; the
// item therefore stays terminal through both the orphan and the reappearance,
// and the address stays available to the next round. That is the correct answer
// rather than a gap: if the transfer never comes back the balance is still at
// the deposit address, and a later session re-observes and re-plans it.
func TestEVMSweepSettledItemSurvivesAnOrphanAndAReappearance(t *testing.T) {
	fixture := settleSweepForReorg(t)
	itemID := sweepUUID(t, fixture.db, `
		SELECT evm_sweep_item_id AS value FROM evm_sweep_leg_executions WHERE id = ?
	`, fixture.executionID)
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_items WHERE id = ? AND status = 'settled'
	`, itemID); got != 1 {
		t.Fatal("the settled sweep did not close its item")
	}

	reorgSweepTransaction(t, fixture)
	assertSweepExecutionStatus(t, fixture.db, fixture.executionID, "reorg_pending")
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_items WHERE id = ? AND status = 'settled'
	`, itemID); got != 1 {
		t.Fatal("an orphaned sweep reopened its terminal item")
	}

	reappearSweepTransaction(t, fixture)
	assertSweepExecutionStatus(t, fixture.db, fixture.executionID, "settled")
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_items WHERE id = ? AND status = 'settled'
	`, itemID); got != 1 {
		t.Fatal("a reappeared sweep did not leave its item terminal")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations AS reservation
		  JOIN evm_sweep_items AS item ON item.id = reservation.evm_sweep_item_id
		 WHERE item.id = ? AND reservation.status = 'consumed'
	`, itemID); got != 1 {
		t.Fatal("the reorg round trip disturbed the consumed hold")
	}
}

// sweepUUID reads one uuid column. gorm cannot scan a uuid into a bare
// uuid.UUID (it treats [16]byte as a byte slice), so the destination carries an
// explicit column tag.
func sweepUUID(t *testing.T, db *gorm.DB, query string, args ...any) uuid.UUID {
	t.Helper()
	var row struct {
		Value uuid.UUID `gorm:"column:value"`
	}
	if err := db.Raw(query, args...).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Value == uuid.Nil {
		t.Fatalf("query returned no uuid: %s", query)
	}
	return row.Value
}

// TestEVMSweepTwoAssetsAtOneAddressTakeTurns is the fairness acceptance case.
//
// uq_evm_sweep_items_active_lane used to be keyed on (blockchain, address) with
// no asset in it. A round opens one session per sweepable ASSET, so whichever
// session enrolled an address first took it and every other asset's session
// recorded that address as `address_lane_busy` — a TERMINAL skip, for the whole
// round, with no fairness rule and no retry. A wallet holding both ETH and USDC
// had one of the two swept per round, decided by planning order, and nothing
// reported the other.
//
// Keying the index per asset does NOT weaken the rule that two assets at one
// address may never sign concurrently: that exclusion lives on the fee hold,
// where validate_new_evm_sweep_fee_reservation takes the address lane lock and
// refuses over active_evm_address_lanes. This proves both halves — the token
// asset is admitted to the round while the native asset is mid-flight, and the
// address stays occupied until the native sweep's hold is gone.
func TestEVMSweepTwoAssetsAtOneAddressTakeTurns(t *testing.T) {
	fixture, prepared := seedBroadcastSweep(t)
	networks := []uuid.UUID{fixture.asset.BlockchainID}
	source := strings.ToLower(*fixture.wallet.Address)

	store, err := evmsweep.NewStore(fixture.db, sweepPolicySet(t, fixture.asset))
	if err != nil {
		t.Fatal(err)
	}
	// The token asset opens and plans its own round while the native asset's
	// sweep is signed and broadcast at the same address.
	if err := store.QueueDueEVMSessions(
		context.Background(), "two-asset-lane", networks); err != nil {
		t.Fatalf("the session tick failed while an address was mid-sweep: %v", err)
	}
	planSweepSession(t, store, fixture.asset, "two-asset-planner")

	var token models.EVMSweepItem
	if err := fixture.db.Where(
		"deposit_wallet_id = ? AND chain_asset_id = ?",
		fixture.wallet.ID, fixture.asset.TokenAssetID,
	).Take(&token).Error; err != nil {
		t.Fatalf("the token asset enrolled nothing at an address the native asset "+
			"is sweeping: %v", err)
	}
	if token.Status != models.EVMSweepItemStatusQueued || token.SkipReasonCode != nil {
		t.Fatalf("token item = status %s reason %q, want queued with no reason — "+
			"one asset must not write another off for the round",
			token.Status, sweepSkipReason(token))
	}

	// The signing mutex is intact: the address is still occupied, by the sweep
	// that is actually in flight, so the token asset must wait rather than draw a
	// second nonce from the same account.
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM active_evm_address_lanes
		 WHERE blockchain_id = ? AND address = ? AND owner_kind = 'sweep'
	`, fixture.asset.BlockchainID, source); got != 1 {
		t.Fatalf("sweep-owned address lanes = %d while a sweep is in flight, want 1",
			got)
	}

	// When the native sweep finishes, the address frees and the token item is
	// still there, still queued: its turn, not its loss.
	finishNativeSweepRound(t, fixture, prepared)
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM active_evm_address_lanes
		 WHERE blockchain_id = ? AND address = ?
	`, fixture.asset.BlockchainID, source); got != 0 {
		t.Fatalf("address lanes after the native sweep settled = %d, want 0", got)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE id = ? AND status = 'queued' AND skip_reason_code IS NULL
	`, token.ID); got != 1 {
		t.Fatal("the token item did not survive the native asset's round")
	}
}

// sweepSkipReason renders an item's skip reason for a failure message. A bare
// *string prints as a pointer address, which tells a reader nothing about WHY
// the item left the lane.
func sweepSkipReason(item models.EVMSweepItem) string {
	if item.SkipReasonCode == nil {
		return ""
	}
	return *item.SkipReasonCode
}
