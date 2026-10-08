package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/outbound"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type topUpPlan struct {
	Case       *string `gorm:"column:case_status"`
	Superseded *string `gorm:"column:superseded"`
	Execution  string  `gorm:"column:execution_status"`
	Reason     *string `gorm:"column:reason"`
	Allocation string  `gorm:"column:allocation_status"`
	Hold       string  `gorm:"column:hold"`
	HoldReason *string `gorm:"column:hold_reason"`
	Item       string  `gorm:"column:item"`
	ItemReason *string `gorm:"column:item_reason"`
	Frozen     int64   `gorm:"column:frozen"`
	Proofs     int64   `gorm:"column:proofs"`
	Lanes      int64   `gorm:"column:treasury_lanes"`
}

func readTopUpPlan(t *testing.T, fixture twoLegSigningFixture, executionID uuid.UUID) topUpPlan {
	t.Helper()
	var plan topUpPlan
	if err := fixture.db.Raw(`
		SELECT reorg_case.status AS case_status, reorg_case.superseded_reason_code AS superseded,
		       execution.status AS execution_status, execution.attention_reason_code AS reason,
		       allocation.status AS allocation_status,
		       reservation.status AS hold, reservation.release_reason_code AS hold_reason,
		       item.status AS item, item.skip_reason_code AS item_reason,
		       (SELECT count(*) FROM project_asset_accounts
		         WHERE blockchain_id = execution.blockchain_id AND status = 'frozen') AS frozen,
		       (SELECT count(*) FROM evm_nonce_consumption_proofs AS proof
		         WHERE proof.blockchain_id = allocation.blockchain_id AND proof.address = allocation.address
		           AND proof.nonce = allocation.nonce) AS proofs,
		       (SELECT count(*) FROM active_evm_address_lanes AS lane
		         WHERE lane.blockchain_id = execution.blockchain_id AND lane.address = ?) AS treasury_lanes
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_items AS item ON item.id = execution.evm_sweep_item_id
		  JOIN evm_sweep_fee_reservations AS reservation ON reservation.id = execution.fee_reservation_id
		  JOIN evm_sweep_nonce_allocations AS allocation ON allocation.evm_sweep_leg_execution_id = execution.id
		  LEFT JOIN LATERAL (
		       SELECT status, superseded_reason_code FROM evm_sweep_canonical_reorg_cases
		        WHERE evm_sweep_leg_execution_id = execution.id ORDER BY generation DESC LIMIT 1
		  ) AS reorg_case ON TRUE
		 WHERE execution.id = ?`, sweepTreasuryAddress, executionID).Scan(&plan).Error; err != nil {
		t.Fatal(err)
	}
	return plan
}

func text(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// The top-up's signed transaction, for its nonce and its exact bytes.
func signedTopUp(t *testing.T, fixture twoLegSigningFixture, executionID uuid.UUID) (*types.Transaction, []byte) {
	t.Helper()
	var wire []byte
	if err := fixture.db.Raw(`SELECT signed_transaction_bytes FROM evm_sweep_signed_transaction_intents
		WHERE evm_sweep_leg_execution_id = ?`, executionID).Row().Scan(&wire); err != nil {
		t.Fatal(err)
	}
	var signed types.Transaction
	if err := signed.UnmarshalBinary(wire); err != nil {
		t.Fatal(err)
	}
	return &signed, wire
}

// One reconciliation tick as the runtime role, the treasury's nonce at the confirmed block read from node.
func reconcileTopUp(t *testing.T, fixture twoLegSigningFixture, node *recoveryNode) error {
	t.Helper()
	healSweepCheckpoint(t, reorgedSweep{reorg: sweepReorgFixture{db: fixture.db,
		blockchainID: fixture.asset.BlockchainID, checkpointID: fixture.checkpoint.ID}})
	time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
	var err error
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err = runReconciliation(newRecoveryWorkerOver(t, runtime, fixture.asset, fixture.resolver, node,
			recoveryRetryDelay))
	})
	return err
}

// The nonce another transaction took at the confirmed block: the account's count is past it.
func nonceTaken(signed *types.Transaction) *recoveryNode {
	return &recoveryNode{canonicalNonce: signed.Nonce() + 1, pending: signed.Nonce() + 1, baseFee: signed.GasFeeCap()}
}

func assertTopUpPlanEnded(t *testing.T, plan topUpPlan, reason string) {
	t.Helper()
	if plan.Execution != "operator_attention" || text(plan.Reason) != reason ||
		plan.Allocation != "confirmed" || plan.Item != "skipped" || text(plan.ItemReason) != "nonce_consumed_elsewhere" ||
		plan.Hold != "released" || text(plan.HoldReason) != "nonce_consumed_elsewhere" || plan.Proofs != 1 ||
		text(plan.Case) != "resolved" || plan.Frozen != 0 || plan.Lanes != 0 {
		t.Fatalf("plan = %+v (case %s/%s, reason %s, item %s, hold %s): want it ended on the proof, the case "+
			"resolved, nothing frozen and the treasury free", plan, text(plan.Case), text(plan.Superseded),
			text(plan.Reason), text(plan.ItemReason), text(plan.HoldReason))
	}
}

// A reorged top-up whose bytes the lane sent while its nonce was free, and which it then ended once another treasury
// transaction took that nonce. later is a gas-less wallet created before the top-up settled.
func endedReorgedTopUp(t *testing.T) (twoLegSigningFixture, topUpLeg, models.DepositWallet) {
	t.Helper()
	fixture := newTwoLegSigningFixture(t)
	later := newSweepDepositWallet(t, fixture.db, fixture.asset)
	settleTwoLegGasTopUp(t, fixture)
	topUp := reorgTopUp(t, fixture)
	signed, wire := signedTopUp(t, fixture, topUp.ExecutionID)

	free := &recoveryNode{canonicalNonce: signed.Nonce(), pending: signed.Nonce(), baseFee: signed.GasFeeCap()}
	if err := reconcileTopUp(t, fixture, free); err != nil {
		t.Fatalf("reconcile with the nonce free: %v", err)
	}
	if plan := readTopUpPlan(t, fixture, topUp.ExecutionID); len(free.sent) != 1 || string(free.sent[0]) != string(wire) ||
		plan.Execution != "reorg_pending" || plan.Hold != "active" || plan.Proofs != 0 {
		t.Fatalf("with the nonce free: %d sends, plan %+v; want the exact bytes sent and the plan kept",
			len(free.sent), plan)
	}

	taken := nonceTaken(signed)
	if err := reconcileTopUp(t, fixture, taken); err != nil {
		t.Fatalf("reconcile with the nonce taken: %v", err)
	}
	plan := readTopUpPlan(t, fixture, topUp.ExecutionID)
	assertTopUpPlanEnded(t, plan, "nonce_consumed_elsewhere")
	if len(taken.sent) != 0 || text(plan.Superseded) != "nonce_consumed_elsewhere" {
		t.Fatalf("%d sends over the taken nonce, case superseded as %q", len(taken.sent), text(plan.Superseded))
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_canonical_reorg_cases AS reorg_case
		  JOIN audit_events AS audit ON audit.id = reorg_case.superseded_audit_event_id
		 WHERE reorg_case.evm_sweep_leg_execution_id = ? AND audit.actor_type = 'worker'
		   AND audit.metadata->>'code' = 'nonce_consumed_elsewhere'`, topUp.ExecutionID); got != 1 {
		t.Fatal("the resolved case names no audit row from the lane")
	}
	return fixture, topUp, later
}

// R1 (specula reorg-freeze-sweep C1). The lane sends a reorged top-up's bytes while its nonce is free; once another
// treasury transaction took it, it ends the plan and the treasury serves payouts again.
func TestAReorgedTopUpWhoseNonceWasTakenEndsItsPlan(t *testing.T) {
	fixture, _, _ := endedReorgedTopUp(t)
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if claimed, err := claimTreasuryPayout(t, runtime, fixture.asset); err != nil || claimed == nil {
			t.Fatalf("a payout on the network after the plan ended = %v, want it claimed", err)
		}
	})
}

// U2. Once the plan ended, the next two-leg plan on the network reserves the treasury for its own top-up.
func TestAnEndedReorgedTopUpFreesTheTreasuryForTheNextTwoLegPlan(t *testing.T) {
	fixture, _, later := endedReorgedTopUp(t)
	reserveLaterTwoLegPlan(t, fixture, later)
}

// U2. The ended plan's session completes, the next one enrols another gas-less wallet, and its two-leg plan
// reserves the treasury for its own top-up.
func reserveLaterTwoLegPlan(t *testing.T, fixture twoLegSigningFixture, wallet models.DepositWallet) {
	t.Helper()
	networks := []uuid.UUID{fixture.asset.BlockchainID}
	planning := fixture.erc20ObservationFixture.store
	if err := planning.QueueDueEVMSessions(t.Context(), "later-session", networks); err != nil {
		t.Fatalf("open the next sessions: %v", err)
	}
	var session models.EVMSweepSession
	if err := fixture.db.Where("blockchain_id = ? AND chain_asset_id = ? AND completed_at IS NULL",
		fixture.asset.BlockchainID, fixture.asset.TokenAssetID).Take(&session).Error; err != nil ||
		session.ID == fixture.item.SessionID {
		t.Fatalf("the token's next session = %+v %v; the ended plan's session never completed", session.ID, err)
	}
	for {
		lease, err := planning.ClaimPlanningForNetworks(t.Context(), "later-planner", time.Minute, networks)
		if errors.Is(err, evmsweep.ErrNoPlanningSession) {
			break
		}
		if err != nil {
			t.Fatalf("claim the next planning: %v", err)
		}
		if _, err := planning.AdvancePlanningPage(t.Context(), *lease, 10); err != nil {
			t.Fatalf("plan the next session: %v", err)
		}
	}
	var item models.EVMSweepItem
	if err := fixture.db.Where("session_id = ? AND deposit_wallet_id = ? AND status = 'queued'", session.ID,
		wallet.ID).Take(&item).Error; err != nil {
		t.Fatalf("the later wallet was not enrolled: %v", err)
	}
	later := fixture.erc20ObservationFixture
	later.item, later.wallet = item, wallet
	seedERC20ObservationEffect(t, later, fixture.asset.TokenAssetID, 6, "2", models.ChainEffectKindBalanceDelta)
	observation := observeERC20PlanningBalances(t, later, big.NewInt(2_000_000), big.NewInt(0))
	node := &fakeERC20PlanningNode{chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
		gasEstimates: []uint64{65_000, 21_000}, gasPrice: big.NewInt(2)}
	reserved, _, err := planning.ReserveLatestERC20Plan(t.Context(), reserveRequest(item.ID, observation.ID),
		erc20PlanningNetwork(t, later, "later-rpc", node, erc20PlanningPolicy()))
	if err != nil || reserved.ERC20PlanID == nil {
		t.Fatalf("reserve the later two-leg plan = %+v %v, want it to take the treasury for its top-up", reserved, err)
	}
	if legs := sweepScalar(t, fixture.db, `SELECT count(*) FROM evm_sweep_erc20_plan_legs
		WHERE erc20_plan_id = ? AND kind = 'gas_top_up' AND from_address = ?`, *reserved.ERC20PlanID,
		sweepTreasuryAddress); legs != 1 {
		t.Fatalf("the later plan has %d top-ups from the treasury, want 1", legs)
	}
}

// While its nonce is free the bytes can land, so the door would strand the plan: it refuses, and the lane owns it.
func TestTheDoorRefusesAReorgedTopUpWhosePlanIsOpen(t *testing.T) {
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)
	topUp := reorgTopUp(t, fixture)
	caseID := sweepIDScalar(t, fixture.db, `SELECT id FROM evm_sweep_canonical_reorg_cases
		WHERE evm_sweep_leg_execution_id = ?`, topUp.ExecutionID)
	var err error
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		_, err = ops.SupersedeReorgCase(t.Context(), runtime, ops.SupersedeReorgCaseRequest{
			CaseID: caseID, Operator: "reorg-operator", Reason: "the top-up's nonce looks taken"})
	})
	if !errors.Is(err, ops.ErrReorgedTopUpEndsInTheLane) {
		t.Fatalf("the door on a reorged top-up's case = %v, want ErrReorgedTopUpEndsInTheLane", err)
	}
	if plan := readTopUpPlan(t, fixture, topUp.ExecutionID); text(plan.Case) != "open" ||
		plan.Execution != "reorg_pending" || plan.Hold != "active" || plan.Frozen == 0 {
		t.Fatalf("after the refused door = %+v, want nothing moved", plan)
	}
}

// What the door did to a reorged top-up before this release: parked, its case resolved, the network thawed.
func closeTopUpAtTheOldDoor(t *testing.T, fixture twoLegSigningFixture, topUp topUpLeg) {
	t.Helper()
	caseID := sweepIDScalar(t, fixture.db, `SELECT id FROM evm_sweep_canonical_reorg_cases
		WHERE evm_sweep_leg_execution_id = ?`, topUp.ExecutionID)
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		auditID := uuid.New()
		if err := tx.Exec(`INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at, created_at) VALUES (?, 'admin_user', 'reorg-operator',
			'sweep.canonical_reorg_superseded', 'evm_sweep_leg_execution', ?, '{}'::jsonb, clock_timestamp(),
			clock_timestamp())`, auditID, topUp.ExecutionID.String()).Error; err != nil {
			return err
		}
		if err := tx.Exec(`UPDATE evm_sweep_leg_executions SET status = 'operator_attention',
			attention_reason_code = ?, attention_requested_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE id = ? AND status = 'reorg_pending'`, ops.ReorgCaseClosedCode, topUp.ExecutionID).Error; err != nil {
			return err
		}
		if err := tx.Exec(`UPDATE evm_sweep_canonical_reorg_cases SET status = 'resolved',
			resolved_at = clock_timestamp(), updated_at = clock_timestamp(), superseded_reason_code = ?,
			superseded_audit_event_id = ? WHERE id = ?`, ops.ReorgCaseClosedCode, auditID, caseID).Error; err != nil {
			return err
		}
		var now time.Time
		if err := tx.Raw(`SELECT clock_timestamp()`).Scan(&now).Error; err != nil {
			return err
		}
		return outbound.ThawSweepReorgCaseAccounts(tx, caseID, now)
	}); err != nil {
		t.Fatalf("close the top-up as the door did: %v", err)
	}
}

// A top-up the door closed before this release still owns its plan; the lane ends the plan once the nonce is taken.
func TestATopUpTheDoorClosedEndsItsPlanOnceItsNonceIsTaken(t *testing.T) {
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)
	topUp := reorgTopUp(t, fixture)
	signed, _ := signedTopUp(t, fixture, topUp.ExecutionID)
	closeTopUpAtTheOldDoor(t, fixture, topUp)

	if plan := readTopUpPlan(t, fixture, topUp.ExecutionID); plan.Hold != "active" || plan.Lanes != 1 {
		t.Fatalf("after the old door = %+v, want the plan still holding the treasury", plan)
	}
	if err := reconcileTopUp(t, fixture, nonceTaken(signed)); err != nil {
		t.Fatalf("reconcile with the nonce taken: %v", err)
	}
	assertTopUpPlanEnded(t, readTopUpPlan(t, fixture, topUp.ExecutionID), ops.ReorgCaseClosedCode)
}

// C1b's plan: the token leg a worker claimed and lost before it signed ends with the top-up.
func TestAReorgedTopUpEndsWithItsNeverSignedTokenLeg(t *testing.T) {
	fixture := twoLegPlanWithAnUnsignedTokenLeg(t, func(twoLegSigningFixture, models.DepositWallet, models.ChainBlock) {})
	topUp := reorgTopUp(t, fixture)
	signed, _ := signedTopUp(t, fixture, topUp.ExecutionID)

	if err := reconcileTopUp(t, fixture, nonceTaken(signed)); err != nil {
		t.Fatalf("reconcile with the nonce taken: %v", err)
	}
	assertTopUpPlanEnded(t, readTopUpPlan(t, fixture, topUp.ExecutionID), "nonce_consumed_elsewhere")
	if got := sweepScalarText(t, fixture.db, `SELECT status || '/' || attention_reason_code
		FROM evm_sweep_leg_executions WHERE evm_sweep_item_id = ? AND kind = 'token_transfer'`, fixture.item.ID); got !=
		"operator_attention/nonce_consumed_elsewhere" {
		t.Fatalf("the never-signed token leg is %s, want it parked beside its top-up", got)
	}
}

// A two-leg plan whose top-up settled and whose token leg then signed, sent if send is set. Its worker's lease ran out.
func twoLegPlanWithASignedTokenLeg(t *testing.T, send bool) (twoLegSigningFixture, *types.Transaction) {
	t.Helper()
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)
	lease, err := fixture.store.ClaimPreparation(t.Context(), "signing-token-worker", 2*time.Second,
		[]uuid.UUID{fixture.asset.BlockchainID})
	if err != nil || lease.Kind != "token_transfer" {
		t.Fatalf("claim the token leg: %+v %v", lease, err)
	}
	ageTwoLegPlanEvidence(t, fixture, 10*time.Minute)
	if _, _, err := fixture.erc20ObservationFixture.store.ObserveERC20Balances(t.Context(), fixture.item.ID,
		erc20ObservationNetwork(t, fixture.erc20ObservationFixture, "token-rpc", &fakeERC20BalanceNode{
			chainID: big.NewInt(8453), tokenBalance: big.NewInt(2_000_000),
			nativeBalance: new(big.Int).SetUint64(1_000_000_000_000_000_000)})); err != nil {
		t.Fatalf("re-observe the source: %v", err)
	}
	prepared, err := fixture.store.PrepareSignedAttempt(t.Context(), *lease,
		currentReferenceNonceObservation(t, fixture, *lease, 0))
	if err != nil {
		t.Fatalf("sign the token leg: %v", err)
	}
	if send {
		if err := fixture.store.BroadcastInitial(t.Context(), *prepared, 30*time.Second, time.Second,
			func(context.Context, []byte) (string, error) { return prepared.TxHash, nil }); err != nil {
			t.Fatalf("send the token leg: %v", err)
		}
	}
	time.Sleep(time.Until(lease.ExpiresAt) + 50*time.Millisecond)
	var token types.Transaction
	if err := token.UnmarshalBinary(prepared.SignedTransactionBytes()); err != nil {
		t.Fatal(err)
	}
	return fixture, &token
}

func tokenLegState(t *testing.T, fixture twoLegSigningFixture) string {
	t.Helper()
	return sweepScalarText(t, fixture.db, `SELECT status || '/' || coalesce(attention_reason_code, '-')
		FROM evm_sweep_leg_executions WHERE evm_sweep_item_id = ? AND kind = 'token_transfer'`, fixture.item.ID)
}

// R8: a token leg that signed can still land once its source has gas, so the plan stays while the top-up whose
// nonce was taken parks and its case ends. Its worker died after signing: only its signed bytes keep it out.
func TestAReorgedTopUpKeepsAPlanWhoseTokenLegSigned(t *testing.T) {
	fixture, _ := twoLegPlanWithASignedTokenLeg(t, false)
	topUp := reorgTopUp(t, fixture)
	signed, _ := signedTopUp(t, fixture, topUp.ExecutionID)

	if err := reconcileTopUp(t, fixture, nonceTaken(signed)); err != nil {
		t.Fatalf("reconcile with the top-up's nonce taken: %v", err)
	}
	plan := readTopUpPlan(t, fixture, topUp.ExecutionID)
	if plan.Hold != "active" || plan.Item != "reserved" || tokenLegState(t, fixture) != "signing/-" {
		t.Fatalf("plan = %+v, token leg %s: want it kept while the token leg's signed bytes can land",
			plan, tokenLegState(t, fixture))
	}
	if plan.Execution != "operator_attention" || text(plan.Reason) != "nonce_consumed_elsewhere" ||
		text(plan.Case) != "resolved" || plan.Frozen != 0 || plan.Proofs != 1 {
		t.Fatalf("plan = %+v: want the top-up parked on its proof and its case ended", plan)
	}
}

// A plan whose sent token leg waits on gas its reorged top-up no longer delivers: the top-up parked, by the lane or
// first by the door as before this release, and its taken nonce proven. takeTokenNonce has the node report the token
// leg's nonce taken too.
func parkTopUpBesideSentTokenLeg(t *testing.T, closedAtTheOldDoor bool) (
	twoLegSigningFixture, topUpLeg, *recoveryNode, func(),
) {
	t.Helper()
	fixture, token := twoLegPlanWithASignedTokenLeg(t, true)
	topUp := reorgTopUp(t, fixture)
	signed, _ := signedTopUp(t, fixture, topUp.ExecutionID)
	if closedAtTheOldDoor {
		closeTopUpAtTheOldDoor(t, fixture, topUp)
	}
	deposit, err := types.Sender(types.LatestSignerForChainID(token.ChainId()), token)
	if err != nil {
		t.Fatal(err)
	}
	treasury, err := types.Sender(types.LatestSignerForChainID(signed.ChainId()), signed)
	if err != nil {
		t.Fatal(err)
	}
	node := &recoveryNode{baseFee: token.GasFeeCap(), noncesFor: map[common.Address]uint64{
		treasury: signed.Nonce() + 1, deposit: token.Nonce()}}
	if err := reconcileTopUp(t, fixture, node); err != nil {
		t.Fatalf("reconcile with the treasury's nonce taken: %v", err)
	}
	if plan := readTopUpPlan(t, fixture, topUp.ExecutionID); plan.Hold != "active" ||
		plan.Execution != "operator_attention" || text(plan.Case) != "resolved" || plan.Proofs != 1 {
		t.Fatalf("with only the top-up's nonce taken = %+v, want the top-up parked on its proof and the plan kept", plan)
	}
	return fixture, topUp, node, func() { node.noncesFor[deposit] = token.Nonce() + 1 }
}

// The parked top-up can never spend a treasury nonce again: payouts go out while its plan waits on the token leg.
func TestAParkedTopUpFreesTheTreasuryWhileItsTokenLegWaits(t *testing.T) {
	fixture, _, _, _ := parkTopUpBesideSentTokenLeg(t, false)
	if treasury, source := treasurySweepLanes(t, fixture), sourceSweepLanes(t, fixture); treasury != 0 || source != 1 {
		t.Fatalf("the plan holds %d treasury and %d source lanes, want only the token leg's source", treasury, source)
	}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if claimed, err := claimTreasuryPayout(t, runtime, fixture.asset); err != nil || claimed == nil {
			t.Fatalf("a payout beside the plan its parked top-up keeps = %v, want it claimed", err)
		}
	})
}

// Both legs' nonces taken: the top-up parks first; the sent token leg's own consumed nonce then ends the plan.
func TestAPlanWhoseSentTokenLegsNonceIsTakenTooEnds(t *testing.T) {
	fixture, topUp, node, takeTokenNonce := parkTopUpBesideSentTokenLeg(t, false)
	takeTokenNonce()
	for tick := 0; tick < 2; tick++ {
		if err := reconcileTopUp(t, fixture, node); err != nil {
			t.Fatalf("reconcile with both nonces taken, tick %d: %v", tick, err)
		}
	}
	plan := readTopUpPlan(t, fixture, topUp.ExecutionID)
	if plan.Item != "skipped" || plan.Hold != "released" || tokenLegState(t, fixture) !=
		"operator_attention/nonce_consumed_elsewhere" || plan.Lanes != 0 {
		t.Fatalf("plan = %+v, token leg %s: want the plan ended once neither leg can land", plan,
			tokenLegState(t, fixture))
	}
}

// A token leg a worker still holds parks nothing: the top-up parks at once, and the plan ends once the lease runs out
// with nothing signed.
func TestAReorgedTopUpWaitsOutItsTokenLegsLiveLease(t *testing.T) {
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)
	lease, err := fixture.store.ClaimPreparation(t.Context(), "live-token-worker", 3*time.Second,
		[]uuid.UUID{fixture.asset.BlockchainID})
	if err != nil || lease.Kind != "token_transfer" {
		t.Fatalf("claim the token leg: %+v %v", lease, err)
	}
	topUp := reorgTopUp(t, fixture)
	signed, _ := signedTopUp(t, fixture, topUp.ExecutionID)

	if err := reconcileTopUp(t, fixture, nonceTaken(signed)); err != nil {
		t.Fatalf("reconcile while the token leg's lease is live: %v", err)
	}
	if plan := readTopUpPlan(t, fixture, topUp.ExecutionID); plan.Execution != "operator_attention" ||
		plan.Hold != "active" || tokenLegState(t, fixture) != "signing/-" {
		t.Fatalf("plan = %+v, token leg %s: want the top-up parked and the plan kept", plan, tokenLegState(t, fixture))
	}
	time.Sleep(time.Until(lease.ExpiresAt) + 50*time.Millisecond)
	if err := reconcileTopUp(t, fixture, nonceTaken(signed)); err != nil {
		t.Fatalf("reconcile once the lease ran out: %v", err)
	}
	assertTopUpPlanEnded(t, readTopUpPlan(t, fixture, topUp.ExecutionID), "nonce_consumed_elsewhere")
	if state := tokenLegState(t, fixture); state != "operator_attention/nonce_consumed_elsewhere" {
		t.Fatalf("the never-signed token leg is %s, want it parked beside its top-up", state)
	}
}

// A parked top-up whose own bytes turn up on chain after all no longer proves its nonce taken: its plan holds the
// treasury again, and the token leg's consumed nonce alone does not end the plan.
func TestAParkedTopUpBackOnChainKeepsItsSentTokenLegsPlan(t *testing.T) {
	fixture, topUp, node, takeTokenNonce := parkTopUpBesideSentTokenLeg(t, false)
	testutil.MustExec(t, fixture.db, `
		UPDATE chain_transactions AS transaction
		   SET state = 'detected', reverted_at = NULL, confirmed_at = NULL,
		       inclusion_block_id = block.id, inclusion_position = block.position,
		       inclusion_block_hash = block.block_hash,
		       required_position = block.position + transaction.required_confirmation_count - 1,
		       scanner_stale = FALSE
		  FROM chain_blocks AS block
		 WHERE transaction.id = ? AND block.blockchain_id = transaction.blockchain_id
		   AND block.status = 'canonical' AND block.position = evm_confirmed_position(transaction.blockchain_id)`,
		topUp.TransactionID)
	if lanes := treasurySweepLanes(t, fixture); lanes != 1 {
		t.Fatalf("the plan holds %d treasury lanes with the top-up's own bytes on chain, want 1", lanes)
	}

	takeTokenNonce()
	for tick := 0; tick < 2; tick++ {
		if err := reconcileTopUp(t, fixture, node); err != nil {
			t.Fatalf("reconcile with both nonces taken, tick %d: %v", tick, err)
		}
	}
	if plan := readTopUpPlan(t, fixture, topUp.ExecutionID); plan.Hold != "active" || plan.Item != "reserved" {
		t.Fatalf("plan = %+v, token leg %s: want it kept while the top-up's own bytes are on chain", plan,
			tokenLegState(t, fixture))
	}
}

// A top-up the door closed before this release, beside a sent token leg: the lane proves its nonce taken, which frees
// the treasury, and the token leg's own taken nonce then ends the plan.
func TestATopUpTheDoorClosedBesideASentTokenLegFreesTheTreasury(t *testing.T) {
	fixture, topUp, node, takeTokenNonce := parkTopUpBesideSentTokenLeg(t, true)
	if lanes := treasurySweepLanes(t, fixture); lanes != 0 {
		t.Fatalf("the plan holds %d treasury lanes once the door-closed top-up's nonce is proven taken, want 0", lanes)
	}
	takeTokenNonce()
	for tick := 0; tick < 2; tick++ {
		if err := reconcileTopUp(t, fixture, node); err != nil {
			t.Fatalf("reconcile with both nonces taken, tick %d: %v", tick, err)
		}
	}
	plan := readTopUpPlan(t, fixture, topUp.ExecutionID)
	if plan.Item != "skipped" || plan.Hold != "released" || text(plan.Reason) != ops.ReorgCaseClosedCode ||
		tokenLegState(t, fixture) != "operator_attention/nonce_consumed_elsewhere" {
		t.Fatalf("plan = %+v, token leg %s: want the plan ended once neither leg can land", plan,
			tokenLegState(t, fixture))
	}
}

// The item trigger's side: a reorged top-up's item skips only on a proof that another transaction took its nonce
// while its own bytes are off chain.
func TestAReorgedTopUpsItemSkipsOnlyOnAProofItsNonceWasTaken(t *testing.T) {
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)
	topUp := reorgTopUp(t, fixture)
	signed, _ := signedTopUp(t, fixture, topUp.ExecutionID)
	closeTopUpAtTheOldDoor(t, fixture, topUp)
	var check evmoutbound.ConsumedNonceCheck
	if err := fixture.db.Raw(`
		SELECT allocation.blockchain_id, allocation.address AS source_address, allocation.nonce::text AS nonce,
		       block.id AS block_id, block.position AS block_position, block.block_hash
		  FROM evm_sweep_nonce_allocations AS allocation
		  JOIN chain_blocks AS block ON block.blockchain_id = allocation.blockchain_id
		   AND block.status = 'canonical' AND block.position = evm_confirmed_position(allocation.blockchain_id)
		 WHERE allocation.evm_sweep_leg_execution_id = ?`, topUp.ExecutionID).Scan(&check).Error; err != nil ||
		check.BlockID == uuid.Nil {
		t.Fatalf("read the top-up's allocation and the confirmed block: %+v %v", check, err)
	}
	end := func(tx *gorm.DB) error {
		if err := tx.Exec(`UPDATE evm_sweep_items SET status = 'skipped', skip_reason_code = 'nonce_consumed_elsewhere',
			updated_at = clock_timestamp() WHERE id = ?`, fixture.item.ID).Error; err != nil {
			return err
		}
		return tx.Exec(`UPDATE evm_sweep_fee_reservations SET status = 'released',
			release_reason_code = 'nonce_consumed_elsewhere', released_by = 'proof-test',
			terminal_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE evm_sweep_item_id = ?`, fixture.item.ID).Error
	}

	err := fixture.db.Transaction(end)
	testutil.RequireRefusal(t, err, "55000", "a reserved EVM sweep item may only be skipped",
		"a reorged top-up's item skipped with no proof its nonce was taken")

	err = fixture.db.Transaction(func(tx *gorm.DB) error {
		if err := evmoutbound.RecordNonceConsumption(tx, check, signed.Nonce()+1, "proof-rpc", "proof-test"); err != nil {
			return err
		}
		// Its own bytes back on chain: the nonce went to them, not to another transaction.
		if err := tx.Exec(`UPDATE chain_transactions SET state = 'detected', reverted_at = NULL, confirmed_at = NULL,
			inclusion_block_id = ?, inclusion_position = ?, inclusion_block_hash = ?,
			required_position = ?::bigint + required_confirmation_count - 1, scanner_stale = FALSE
			WHERE id = ?`, check.BlockID, check.BlockPosition, check.BlockHash, check.BlockPosition,
			topUp.TransactionID).Error; err != nil {
			return err
		}
		return end(tx)
	})
	testutil.RequireRefusal(t, err, "55000", "a reserved EVM sweep item may only be skipped",
		"a reorged top-up's item skipped while its own bytes are on chain")

	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		if err := evmoutbound.RecordNonceConsumption(tx, check, signed.Nonce()+1, "proof-rpc", "proof-test"); err != nil {
			return err
		}
		return end(tx)
	}); err != nil {
		t.Fatalf("the item of a top-up whose nonce is proven taken: %v", err)
	}
	if plan := readTopUpPlan(t, fixture, topUp.ExecutionID); plan.Item != "skipped" || plan.Hold != "released" {
		t.Fatalf("plan = %+v, want it ended on the proof", plan)
	}
	if state := sweepScalarText(t, fixture.db, `SELECT state FROM chain_transactions WHERE id = ?`,
		topUp.TransactionID); state != "reverted" {
		t.Fatalf("the top-up's transaction is %s, want it still reverted", state)
	}
}
