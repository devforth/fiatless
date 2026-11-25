package evmsweep

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/quarantine"
	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"
	"fiatless/internal/tronoutbound"
	tronaddress "fiatless/pkg/blockchains/tron/address"
	api_tronpb "fiatless/pkg/proto/tron/api"
	core_tronpb "fiatless/pkg/proto/tron/core"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Tron mainnet's answers to the treasury probe, USDT's transfer of nothing from a holder to itself.
const (
	tronProbeHolder      = "tron-mainnet-usdt-self-transfer-zero-from-holder.json"
	tronProbeFresh       = "tron-mainnet-usdt-self-transfer-zero-from-fresh.json"
	tronProbeBlacklisted = "tron-mainnet-usdt-self-transfer-zero-from-blacklisted.json"
)

// Answers one recorded simulation, and keeps the calls it was asked.
type recordedTronWallet struct {
	api_tronpb.UnimplementedWalletServer
	answer *api_tronpb.TransactionExtention
	asked  []*core_tronpb.TriggerSmartContract
}

func (w *recordedTronWallet) TriggerConstantContract(
	_ context.Context, call *core_tronpb.TriggerSmartContract,
) (*api_tronpb.TransactionExtention, error) {
	w.asked = append(w.asked, call)
	return w.answer, nil
}

// The probe asks exactly what was recorded and reads each answer as mainnet meant it: USDT's false with its Transfer
// log passes, a fresh treasury no transaction has created passes, and the blacklisted holder's revert refuses, as
// the blacklist refuses the transfer of 1 unit that confirms it.
func TestTheTreasuryProbeReadsTronMainnetsRecordedAnswers(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{tronProbeHolder: false, tronProbeFresh: false, tronProbeBlacklisted: true} {
		t.Run(name, func(t *testing.T) {
			recorded := testutil.RecordedTronSimulation(t, name)
			wallet := &recordedTronWallet{answer: recorded.Answer}
			worker := &TronSweepWorker{chainSweepWorker: chainSweepWorker{nodeTimeout: 10 * time.Second},
				planning: TronPlanningNetwork{node: serveTronNode(t, wallet)}}
			refused, err := worker.probeTreasury(context.Background(), treasuryProbeTarget{
				Treasury: recorded.Owner, Contract: recorded.Contract,
			})
			if err != nil || refused != want {
				t.Fatalf("the probe read refused=%t err=%v, want refused=%t", refused, err, want)
			}
			one := append([]byte{}, recorded.Data...)
			one[len(one)-1] = 1
			asks := [][]byte{recorded.Data}
			if want {
				asks = append(asks, one)
			}
			owner, _ := tronaddress.NewTronAddressFromBase58(recorded.Owner)
			contract, _ := tronaddress.NewTronAddressFromBase58(recorded.Contract)
			if len(wallet.asked) != len(asks) {
				t.Fatalf("the probe asked %d times, want %d", len(wallet.asked), len(asks))
			}
			for index, asked := range wallet.asked {
				if !bytes.Equal(asked.OwnerAddress, owner.Bytes()) || !bytes.Equal(asked.ContractAddress, contract.Bytes()) ||
					!bytes.Equal(asked.Data, asks[index]) {
					t.Fatalf("ask %d was %+v, not the treasury's transfer to itself of %d", index, asked, index)
				}
			}
		})
	}
}

// The treasury's probe answered per token, as mainnet answered it; every other call as the fixture's ledger.
type treasuryProbeTronNode struct {
	*tronLedgerNode
	treasury string
	refusals map[string]*TronSweepNode
	// The refusals answer only a transfer of nothing, as a token that refuses any such transfer does.
	nothingOnly bool
	fault       error
	probes      map[string]int
	// Runs first in every estimate, as another lane's write landing while the call is in flight.
	during func(owner string)
}

func (n *treasuryProbeTronNode) EstimateEnergyAtHead(
	ctx context.Context, owner, contract string, data []byte,
) (tronoutbound.Energy, error) {
	if n.during != nil {
		n.during(owner)
	}
	if owner != n.treasury {
		return n.tronLedgerNode.EstimateEnergyAtHead(ctx, owner, contract, data)
	}
	n.probes[contract]++
	if n.fault != nil {
		return tronoutbound.Energy{}, n.fault
	}
	nothing := new(big.Int).SetBytes(data[len(data)-32:]).Sign() == 0
	if refusal, ok := n.refusals[contract]; ok && (nothing || !n.nothingOnly) {
		return refusal.EstimateEnergyAtHead(ctx, owner, contract, data)
	}
	return n.tronLedgerNode.EstimateEnergyAtHead(ctx, owner, contract, data)
}

func probeTronTreasury(t *testing.T, f *tronTRC20SweepFixture, worker *TronSweepWorker) *treasuryProbeTronNode {
	t.Helper()
	node := &treasuryProbeTronNode{tronLedgerNode: f.node, treasury: f.treasury.Address(),
		refusals: map[string]*TronSweepNode{}, probes: map[string]int{}}
	worker.planning.node = node
	return node
}

func (n *treasuryProbeTronNode) refuse(t *testing.T, contract string) {
	t.Helper()
	n.refusals[contract] = serveTronNode(t, blacklistedHolderWallet{
		answer: testutil.RecordedTronSimulation(t, tronProbeBlacklisted).Answer})
}

func heldAsset(t *testing.T, core *consolidationCore, asset uuid.UUID) bool {
	t.Helper()
	return core.scalar(t, `SELECT count(*) FROM treasury_transfer_refusals WHERE blockchain_id = ? AND chain_asset_id = ?`,
		core.blockchainID, asset) == 1
}

// Planned, so no top-up and no fee hold either.
func plannedLegs(t *testing.T, core *consolidationCore, item uuid.UUID) int64 {
	t.Helper()
	return core.scalar(t, `
		SELECT count(*) FROM evm_sweep_erc20_plan_legs AS leg
		  JOIN evm_sweep_erc20_plans AS plan ON plan.id = leg.erc20_plan_id
		 WHERE plan.evm_sweep_item_id = ?`, item)
}

// The issuer froze the Tron treasury or paused the token: every pass probes once, holds the token by name and
// charges nothing; the first pass the token accepts the treasury's transfer again plans the wallet.
func TestATronTokenThatRefusesTheTreasuryWaitsUnchargedThenResumes(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	node := probeTronTreasury(t, f, f.worker)
	node.refuse(t, trc20SweepFixtureContract)
	item := planTronTokenItem(t, f)
	ctx := context.Background()
	const passes = 4
	for pass := 0; pass < passes; pass++ {
		if err := f.worker.ReserveNext(ctx); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "queued" || got.AttemptCount != 0 ||
		got.FailureCode != "" {
		t.Fatalf("the held token's item is %+v, want queued and never charged", got)
	}
	if !heldAsset(t, f.consolidationCore, f.tokenAsset) {
		t.Fatal("the token that refuses the treasury is not held")
	}
	if legs := plannedLegs(t, f.consolidationCore, item); legs != 0 {
		t.Fatalf("the held token has %d planned legs", legs)
	}
	if holds := f.scalar(t, `SELECT count(*) FROM evm_sweep_fee_reservations WHERE evm_sweep_item_id = ?`,
		item); holds != 0 {
		t.Fatalf("the held token has %d fee holds", holds)
	}
	if state := testutil.SetAsideState(t, f.db, quarantine.SweepItem, f.depositID); state != "none" {
		t.Fatalf("the held token's wallet is set aside: %s", state)
	}
	// The transfer of nothing, and the transfer of 1 unit that confirms its refusal.
	if probes := node.probes[trc20SweepFixtureContract]; probes != 2*passes {
		t.Fatalf("%d probes in %d passes, want two a pass", probes, passes)
	}

	delete(node.refusals, trc20SweepFixtureContract)
	for pass := 0; pass < 3 && readChargedItem(t, f.consolidationCore, item).Status == "queued"; pass++ {
		if err := f.worker.ReserveNext(ctx); err != nil {
			t.Fatalf("pass %d after the token resumed: %v", pass, err)
		}
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "reserved" || got.AttemptCount != 0 ||
		heldAsset(t, f.consolidationCore, f.tokenAsset) || plannedLegs(t, f.consolidationCore, item) != 2 {
		t.Fatalf("once the token accepts the treasury's transfer the item is %+v, want reserved with its two legs", got)
	}
}

// A TRC-20 that refuses any transfer of nothing but moves 1 unit is not frozen: the treasury's transfer of 1 unit
// answers the refusal of nothing, so nothing is held and the wallet is planned.
func TestATronTokenThatRefusesOnlyATransferOfNothingIsNotHeld(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	node := probeTronTreasury(t, f, f.worker)
	node.refuse(t, trc20SweepFixtureContract)
	node.nothingOnly = true
	item := planTronTokenItem(t, f)
	for pass := 0; pass < 3 && readChargedItem(t, f.consolidationCore, item).Status == "queued"; pass++ {
		if err := f.worker.ReserveNext(context.Background()); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "reserved" ||
		heldAsset(t, f.consolidationCore, f.tokenAsset) || node.probes[trc20SweepFixtureContract] != 2 {
		t.Fatalf("the token is %+v after %d probes, want reserved after its transfers of nothing and of 1 unit",
			got, node.probes[trc20SweepFixtureContract])
	}
}

// The lane runs as fiatless_runtime, so the hold is written and lifted with that role's grants, not the owner's.
func TestTheTreasuryHoldRunsAsTheRoleItActuallyHas(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	item := planTronTokenItem(t, f)
	runtime := runtimeLogin(t, f.db)
	policies, err := NewPolicySet(tronFixturePolicies("0"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(runtime, policies)
	if err != nil {
		t.Fatal(err)
	}
	executions, err := NewTronExecutionStore(runtime, policies, f.executions.tronResolver.(tronSweepKeyring))
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewTronSweepWorker(store, executions, f.worker.observation, f.worker.planning, f.broadcaster,
		TronSweepWorkerConfig{Owner: tronSweepFixtureOwner, LeaseDuration: 2 * time.Minute, PlanningPageSize: 50,
			NodeTimeout: 20 * time.Second, BroadcastTimeout: 15 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	node := probeTronTreasury(t, f, worker)
	node.refuse(t, trc20SweepFixtureContract)
	if err := worker.ReserveNext(context.Background()); err != nil || !heldAsset(t, f.consolidationCore, f.tokenAsset) {
		t.Fatalf("the runtime role did not hold the token: %v", err)
	}
	delete(node.refusals, trc20SweepFixtureContract)
	if err := worker.ReserveNext(context.Background()); err != nil || heldAsset(t, f.consolidationCore, f.tokenAsset) {
		t.Fatalf("the runtime role did not lift the hold: %v", err)
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "reserved" {
		t.Fatalf("the token is %+v once the runtime lifted its hold, want reserved", got)
	}
}

// A probe the node does not answer says nothing about the token, and USDT checks the sender alone, so the plan's own
// simulation would pass a frozen treasury: the wallet waits, uncharged and with nothing held, named once, and once a
// probe answers, the wait's end is named and the wallet planned.
func TestATronTreasuryProbeTheNodeDoesNotAnswerHoldsNothing(t *testing.T) {
	f := newTronTRC20SweepFixture(t)
	node := probeTronTreasury(t, f, f.worker)
	node.fault = &TronSweepRPCError{cause: errors.New("dial tcp: connection refused")}
	item := planTronTokenItem(t, f)
	logs := captureWorkerLog(t)
	for pass := range 3 {
		if err := f.worker.ReserveNext(context.Background()); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}
	if node.probes[trc20SweepFixtureContract] == 0 {
		t.Fatal("the treasury was never probed, so this proves nothing")
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "queued" || got.AttemptCount != 0 ||
		heldAsset(t, f.consolidationCore, f.tokenAsset) {
		t.Fatalf("an unanswered probe left the item %+v, want it waiting, uncharged, and nothing held", got)
	}
	const waits = "the token's treasury probe at the head went unanswered"
	if logged := logs.String(); strings.Count(logged, waits) != 1 || !strings.Contains(logged, "DepositsNotSwept") ||
		strings.Contains(logged, "connection refused") {
		t.Fatalf("logged %s; want the wait named once with its next step and no node text", logged)
	}
	node.fault = nil
	if err := f.worker.ReserveNext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "reserved" ||
		heldAsset(t, f.consolidationCore, f.tokenAsset) ||
		!strings.Contains(logs.String(), "the token's treasury probe at the head answers again") {
		t.Fatalf("answered, the item is %+v, logging %s; want it planned and the wait's end named", got, logs.String())
	}
}

// A pass probes the tokens queued when it reads its targets. One queued after that, as while it probes the others,
// sits the pass out unprobed and uncharged; the next pass asks, finds the freeze and holds it.
func TestATronTokenQueuedDuringThePassWaitsForTheNextPassToAsk(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	node := probeTronTreasury(t, f, f.worker)
	node.refuse(t, trc20SweepFixtureContract)
	ctx := context.Background()
	var item uuid.UUID
	read := false
	if err := f.db.Callback().Row().After("gorm:row").Register("test:queue-during-the-pass", func(tx *gorm.DB) {
		if !read && strings.Contains(tx.Statement.SQL.String(), "SELECT refusal.refused_at FROM treasury_transfer_refusals") {
			read = true
			item = planTronTokenOnly(t, f)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatal(err)
	}
	if item == uuid.Nil {
		t.Fatal("the token was never queued during the pass, so this proves nothing")
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "queued" || got.AttemptCount != 0 ||
		node.probes[trc20SweepFixtureContract] != 0 {
		t.Fatalf("queued during the pass, the token's item is %+v after %d probes; want it waiting, unprobed and "+
			"uncharged", got, node.probes[trc20SweepFixtureContract])
	}
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatal(err)
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "queued" ||
		!heldAsset(t, f.consolidationCore, f.tokenAsset) || node.probes[trc20SweepFixtureContract] == 0 {
		t.Fatalf("the next pass left the item %+v, the token held=%t; want it asked, found frozen and held", got,
			heldAsset(t, f.consolidationCore, f.tokenAsset))
	}
}

// A payout lane lifts the row while the pass's probe is in flight (the payout lanes lift unconditionally): the pass saw
// the treasury refusing, so the token still sits it out.
func TestATronPassThatSawTheTreasuryRefusingHoldsTheTokenThoughItsRowIsLifted(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	node := probeTronTreasury(t, f, f.worker)
	node.refuse(t, trc20SweepFixtureContract)
	item := planTronTokenItem(t, f)
	ctx := context.Background()
	if err := f.worker.ReserveNext(ctx); err != nil || !heldAsset(t, f.consolidationCore, f.tokenAsset) {
		t.Fatalf("the first pass did not hold the refusing token: %v", err)
	}
	node.during = func(owner string) {
		if owner == f.treasury.Address() {
			node.during = nil
			if err := treasurycustody.RecordTransferRefusal(ctx, f.db, f.blockchainID, f.tokenAsset, false); err != nil {
				t.Error(err)
			}
		}
	}
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatal(err)
	}
	if node.during != nil || heldAsset(t, f.consolidationCore, f.tokenAsset) {
		t.Fatal("the row was not lifted during the probe, so this proves nothing")
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "queued" || got.AttemptCount != 0 ||
		plannedLegs(t, f.consolidationCore, item) != 0 {
		t.Fatalf("the wallet is %+v after a pass that saw the treasury refusing, want queued and unplanned", got)
	}
}

// Opens both Tron sessions and plans the token's alone: the native one stays claimed, so its wallet is no candidate.
func planTronTokenOnly(t *testing.T, f *tronTRC20SweepFixture) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue the Tron sessions: %v", err)
	}
	for range 2 {
		lease, err := f.store.ClaimPlanningForNetworks(ctx, "tron-planner", time.Minute, []uuid.UUID{f.blockchainID})
		if err != nil || lease == nil {
			t.Fatalf("claim planning: lease=%v err=%v", lease, err)
		}
		if lease.ChainAssetID != f.tokenAsset {
			continue
		}
		if _, err := f.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
			t.Fatalf("plan the token: %v", err)
		}
		return uuid.MustParse(f.text(t, `SELECT id::text FROM evm_sweep_items WHERE blockchain_id = ? AND chain_asset_id = ?`,
			f.blockchainID, f.tokenAsset))
	}
	t.Fatal("the token's session was never claimed")
	return uuid.Nil
}

// A row a payout lane keeps for a native asset (Solana's, XRPL's or Bitcoin's dry run) holds no sweep: the hold is a
// token's alone, and native sweeps never wait on it.
func TestARefusalOfTheNativeAssetHoldsNoSweep(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	f.requestAsset(t, f.nativeAsset)
	f.creditDeposit(t, f.nativeAsset, "5")
	f.node.trx[f.deposit.Address()] = big.NewInt(5_000_000)
	node := probeTronTreasury(t, f, f.worker)
	node.refuse(t, trc20SweepFixtureContract)
	testutil.MustExec(t, f.db, `INSERT INTO treasury_transfer_refusals (blockchain_id, chain_asset_id) VALUES (?, ?)`,
		f.blockchainID, f.nativeAsset)
	planTronTokenItem(t, f)
	native := uuid.MustParse(f.text(t, `SELECT id::text FROM evm_sweep_items WHERE chain_asset_id = ?`, f.nativeAsset))
	if err := f.worker.ReserveNext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := readChargedItem(t, f.consolidationCore, native); got.Status != "reserved" {
		t.Fatalf("the native sweep beside a native refusal row and a held token is %+v, want reserved", got)
	}
}

// A second TRC-20 on the deposit wallet, swept by its own policy; the fixture's node holds 100 of every token.
func (f *tronTRC20SweepFixture) listSecondToken(t *testing.T, contract string) (uuid.UUID, *TronSweepWorker) {
	t.Helper()
	key := TronProfile.tokenAssetKey(contract)
	asset := provisioning.DeriveCanonicalAssetID(f.blockchainID, key)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals,
			identity, registered_revision, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'tron_trc20', 'atomic_integer', 6,
			jsonb_build_object('contract_address', ?::text), 1, now(), now())`,
		asset, f.blockchainID, f.coinID, key, contract)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled,
			sweep_enabled, allowlist_revision, verified_position, verified_block_hash,
			created_at, updated_at
		) VALUES (?, ?, 'active', true, true, true, 1, 1, ?, now(), now())`,
		asset, f.blockchainID, f.seed.blockHash(t, "ab"))
	f.requestAsset(t, asset)
	f.creditDeposit(t, asset, "100")
	policies := append(tronFixturePolicies("0"), AssetPolicy{Namespace: TronProfile.Namespace,
		Reference: tronSweepFixtureReference, AssetKey: key, MinimumSweepAmount: "1", RetainAmount: "0"})
	return asset, restartTronLane(t, f, policies)
}

// USDT refuses the treasury while another token accepts it: only USDT waits, and the other token is planned.
func TestATokenThatRefusesTheTreasuryHoldsOnlyItself(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	const other = "TCFLL5dx5ZJdKnWuesXxi1VPwjLVmWZZy9"
	otherAsset, worker := f.listSecondToken(t, other)
	node := probeTronTreasury(t, f, worker)
	node.refuse(t, trc20SweepFixtureContract)
	ctx := context.Background()
	if err := worker.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	for planned := 0; planned < 3; planned++ {
		if err := worker.PlanNext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	itemOf := func(asset uuid.UUID) uuid.UUID {
		return uuid.MustParse(f.text(t, `
			SELECT id::text FROM evm_sweep_items WHERE blockchain_id = ? AND chain_asset_id = ?`,
			f.blockchainID, asset))
	}
	usdt, accepted := itemOf(f.tokenAsset), itemOf(otherAsset)
	for pass := 0; pass < 6 && readChargedItem(t, f.consolidationCore, accepted).Status == "queued"; pass++ {
		if err := worker.ReserveNext(ctx); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}
	if got := readChargedItem(t, f.consolidationCore, accepted); got.Status != "reserved" ||
		heldAsset(t, f.consolidationCore, otherAsset) {
		t.Fatalf("the token that accepts the treasury is %+v, want reserved and not held", got)
	}
	if got := readChargedItem(t, f.consolidationCore, usdt); got.Status != "queued" || got.AttemptCount != 0 ||
		!heldAsset(t, f.consolidationCore, f.tokenAsset) {
		t.Fatalf("the token that refuses the treasury is %+v, want held and never charged", got)
	}
}

// The reservation's re-read holds a token's wallets only, as the candidate query does: a payout lane's row for any
// other asset (a Solana dry run's, say) holds no sweep.
func TestOnlyATokensRefusalHoldsItsReservation(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	for asset, want := range map[uuid.UUID]error{f.nativeAsset: nil, f.tokenAsset: ErrTreasuryHold} {
		testutil.MustExec(t, f.db, `INSERT INTO treasury_transfer_refusals (blockchain_id, chain_asset_id) VALUES (?, ?)`,
			f.blockchainID, asset)
		if err := requireNoTreasuryHold(f.db, f.blockchainID, asset); !errors.Is(err, want) {
			t.Fatalf("a refusal row of asset %s answers %v, want %v", asset, err, want)
		}
	}
}

func refusedAtText(t *testing.T, f *tronTRC20SweepFixture) string {
	t.Helper()
	return f.text(t, `SELECT COALESCE(refused_at::text, '') FROM treasury_transfer_refusals
		WHERE blockchain_id = ? AND chain_asset_id = ?`, f.blockchainID, f.tokenAsset)
}

// An earlier freeze's row stands and the token accepts the treasury again; the payout lane records a re-freeze it saw
// at the head while the hold's probe is in flight. The pass lifts only the row it read, so the newer refusal stands.
func TestTheTronHoldsLiftKeepsARefusalRecordedDuringItsProbe(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	node := probeTronTreasury(t, f, f.worker)
	item := planTronTokenItem(t, f)
	ctx := context.Background()
	refuse := func() {
		if _, _, err := treasurycustody.TokenRefusal(ctx, f.db, f.blockchainID, f.tokenAsset, true); err != nil {
			t.Error(err)
		}
	}
	refuse()
	first := refusedAtText(t, f)
	node.during = func(owner string) {
		if owner == f.treasury.Address() {
			node.during = nil
			refuse()
		}
	}
	passErr := f.worker.ReserveNext(ctx)
	if node.during != nil || node.probes[trc20SweepFixtureContract] == 0 {
		t.Fatal("the probe never ran, so this proves nothing")
	}
	refused := refusedAtText(t, f)
	if refused == "" || refused == first {
		t.Fatalf("refused_at is %q after the re-freeze, want past the first row's %s", refused, first)
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "queued" || got.AttemptCount != 0 ||
		plannedLegs(t, f.consolidationCore, item) != 0 {
		t.Fatalf("the wallet is %+v beside the re-frozen token, want queued, unplanned and never charged", got)
	}
	if passErr != nil {
		t.Fatal(passErr)
	}
}

// A refusal recorded after the candidate query, while the wallet is planned: the reservation reads it and leaves the
// wallet queued, uncharged.
func TestATronTokenHeldWhileItsWalletIsPlannedIsNeitherReservedNorCharged(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	node := probeTronTreasury(t, f, f.worker)
	item := planTronTokenItem(t, f)
	ctx := context.Background()
	node.during = func(owner string) {
		if owner == f.deposit.Address() {
			node.during = nil
			if _, _, err := treasurycustody.TokenRefusal(ctx, f.db, f.blockchainID, f.tokenAsset, true); err != nil {
				t.Error(err)
			}
		}
	}
	passErr := f.worker.ReserveNext(ctx)
	if node.during != nil {
		t.Fatal("the wallet was never planned, so this proves nothing")
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "queued" || got.AttemptCount != 0 ||
		got.FailureCode != "" || !heldAsset(t, f.consolidationCore, f.tokenAsset) {
		t.Fatalf("the wallet is %+v beside a token held while it was planned, want queued and never charged", got)
	}
	if holds := f.scalar(t, `SELECT count(*) FROM evm_sweep_fee_reservations WHERE evm_sweep_item_id = ?`,
		item); holds != 0 {
		t.Fatalf("the held token's wallet has %d fee holds", holds)
	}
	if passErr != nil {
		t.Fatal(passErr)
	}
}

// A token whose wallets a following session drains beside an earlier one is probed once a pass, not once a session:
// the probe answers for the token, and each extra probe spends the node's rate.
func TestATokenTwoSessionsDrainIsProbedOnceAPass(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	node := probeTronTreasury(t, f, f.worker)
	node.refuse(t, trc20SweepFixtureContract)
	planTronTokenOnly(t, f)
	ctx := context.Background()
	// A second wallet asks for the token; the following session enrolls it, the earlier one keeps the first.
	wallet, deposit := uuid.New(), uuid.New()
	address := "T" + strings.Repeat("x", 12) + strings.Repeat("z", 21)
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 999, 'm/44''/195''/0''/0/999', now() - interval '3 minutes', now() - interval '3 minutes')`,
		wallet, address, f.metaID)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts, next_attempt_at, requested_by, completed_at,
			created_at, updated_at)
		VALUES (?, ?, ?, 'probe-once', 'tron_base58check', 'tron_base58check', ?, 'active', 'completed',
		        now() - interval '2 minutes', 10, NULL, 'probe-once-test', now() - interval '2 minutes',
		        now() - interval '3 minutes', now() - interval '2 minutes')`,
		deposit, f.blockchainID, wallet, address)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id,
			allowlist_revision, created_at)
		VALUES (?, ?, ?, 1, now() - interval '3 minutes')`, deposit, f.blockchainID, f.tokenAsset)
	if _, err := f.store.QueueSession(ctx, QueueSessionRequest{
		BlockchainID: f.blockchainID, ChainAssetID: f.tokenAsset, RequestToken: uuid.New(), CreatedBy: "following",
	}); err != nil {
		t.Fatalf("a following session of the token: %v", err)
	}
	for range 2 {
		lease, err := f.store.ClaimPlanningForNetworks(ctx, "tron-planner", time.Minute, []uuid.UUID{f.blockchainID})
		if err != nil || lease == nil {
			t.Fatalf("claim planning: lease=%v err=%v", lease, err)
		}
		if lease.ChainAssetID != f.tokenAsset {
			continue
		}
		if _, err := f.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
			t.Fatalf("plan the following session: %v", err)
		}
		break
	}
	if got := f.scalar(t, `SELECT count(DISTINCT session_id) FROM evm_sweep_items
		WHERE chain_asset_id = ? AND status = 'queued'`, f.tokenAsset); got != 2 {
		t.Fatalf("premise: the token's queued wallets sit in %d sessions, want two", got)
	}

	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatal(err)
	}
	// The transfer of nothing, and the transfer of 1 unit that confirms its refusal.
	if probes := node.probes[trc20SweepFixtureContract]; probes != 2 {
		t.Fatalf("one pass over a token two sessions drain made %d probe calls, want one probe of two", probes)
	}
}
