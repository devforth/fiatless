package evmsweep

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/testutil"

	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	solanaRentFloor        = uint64(solanaoutbound.RentExemptMinimumLamports)
	solanaConsolidationFee = uint64(2 * solanaSweepLamportsPerSig)
)

// Answers as an Agave node's preflight does for the two rent rules a native consolidation meets: the fee payer pays
// 5000 lamports a signature before any instruction and must be left rent-exempt or empty (an empty payer is
// AccountNotFound), and after execution no account that was rent-exempt is left rent-paying.
type agaveCluster struct {
	lamports map[string]uint64
	sent     int
	refused  []string
}

func (c *agaveCluster) Send(_ context.Context, encoded string) (solanaoutbound.SendOutcome, string, error) {
	c.sent++
	wire, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return solanaoutbound.SendAmbiguous, "", err
	}
	transaction, err := solana.TransactionFromBytes(wire)
	if err != nil {
		return solanaoutbound.SendAmbiguous, "", err
	}
	refuse := func(reason string) (solanaoutbound.SendOutcome, string, error) {
		c.refused = append(c.refused, reason)
		return solanaoutbound.SendAmbiguous, "", fmt.Errorf("Transaction simulation failed: %s", reason)
	}
	keys := transaction.Message.AccountKeys
	after := map[string]uint64{}
	for key, value := range c.lamports {
		after[key] = value
	}
	payer, fee := keys[0].String(), uint64(5000*len(transaction.Signatures))
	switch pre := after[payer]; {
	case pre == 0:
		return refuse("Attempt to debit an account but found no record of a prior credit.")
	case pre < fee:
		return refuse("Insufficient funds for fee")
	case pre-fee != 0 && pre-fee < solanaRentFloor:
		return refuse("Transaction results in an account (0) with insufficient funds for rent")
	}
	after[payer] -= fee
	before := map[string]uint64{}
	for key, value := range after {
		before[key] = value
	}
	for _, instruction := range transaction.Message.Instructions {
		if !keys[instruction.ProgramIDIndex].Equals(solana.SystemProgramID) || len(instruction.Data) != 12 ||
			binary.LittleEndian.Uint32(instruction.Data[:4]) != 2 {
			return refuse("this cluster runs native consolidations only")
		}
		from, to := keys[instruction.Accounts[0]].String(), keys[instruction.Accounts[1]].String()
		amount := binary.LittleEndian.Uint64(instruction.Data[4:])
		if after[from] < amount {
			return refuse("custom program error: 0x1")
		}
		after[from] -= amount
		after[to] += amount
	}
	for index, key := range keys {
		was, now := before[key.String()], after[key.String()]
		if (was == 0 || was >= solanaRentFloor) && now != 0 && now < solanaRentFloor {
			return refuse(fmt.Sprintf("Transaction results in an account (%d) with insufficient funds for rent", index))
		}
	}
	c.lamports = after
	return solanaoutbound.SendAccepted, transaction.Signatures[0].String(), nil
}

// The node and the cluster agree on the treasury's lamports.
func (f *solanaSweepFixture) fundTreasury(cluster *agaveCluster, lamports uint64) {
	f.node.lamports[f.treasury.address] = new(big.Int).SetUint64(lamports)
	if cluster != nil {
		cluster.lamports[f.treasury.address] = lamports
	}
}

// One pass of the lane's tasks: open a session, plan, reserve, then sign and send what was reserved.
func (f *solanaSweepFixture) lanePass(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue sessions: %v", err)
	}
	for attempt := 0; attempt < 4; attempt++ {
		lease, err := f.store.ClaimPlanningForNetworks(ctx, "fee-payer-planner", time.Minute,
			[]uuid.UUID{f.blockchainID})
		if err != nil || lease == nil {
			break
		}
		if _, err := f.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
			t.Fatalf("advance planning: %v", err)
		}
	}
	for attempt := 0; attempt < 3; attempt++ {
		if err := f.worker.ReserveNext(ctx); err != nil {
			t.Fatalf("reserve: %v", err)
		}
	}
	// A refused send is an outcome the lane records, not a failed pass.
	if err := f.worker.ProcessNext(ctx); err != nil && !errors.Is(err, ErrInitialBroadcastAmbiguous) {
		t.Fatalf("sign and send: %v", err)
	}
}

// The lane rebuilt on the role it has in production: the hold's reads go through fiatless_runtime's grants.
func (f *solanaSweepFixture) asRuntimeLane(t *testing.T, broadcaster SolanaSweepBroadcaster, run func()) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		policies := solanaSweepPolicies(t)
		store, err := NewStore(runtime, policies)
		if err != nil {
			t.Fatal(err)
		}
		executions, err := NewSolanaExecutionStore(runtime, policies, f.resolver)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := NewSolanaSweepWorker(store, executions, f.worker.observation, f.worker.planning, broadcaster,
			SolanaSweepWorkerConfig{Owner: solanaSweepFixtureOwner, LeaseDuration: 2 * time.Minute,
				PlanningPageSize: 50, NodeTimeout: 20 * time.Second, BroadcastTimeout: 15 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		f.store, f.executions, f.worker = store, executions, worker
		run()
	})
}

func captureSolanaLaneLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

// Nothing planned, held, charged or sent, and the item still queued.
func (f *solanaSweepFixture) requireSweepUntouched(t *testing.T, when string, cluster *agaveCluster) {
	t.Helper()
	got := f.text(t, `
		SELECT item.status || '/' || item.attempt_count || '/' || COALESCE(item.failure_code, '-') || '/' ||
		       (SELECT count(*) FROM evm_sweep_native_plans AS plan WHERE plan.evm_sweep_item_id = item.id) || '/' ||
		       (SELECT count(*) FROM evm_sweep_fee_reservations AS hold WHERE hold.evm_sweep_item_id = item.id)
		  FROM evm_sweep_items AS item
		 WHERE item.blockchain_id = ? AND item.chain_asset_id = ?
		 ORDER BY item.created_at DESC LIMIT 1`, f.blockchainID, f.sweptAsset)
	if got != "queued/0/-/0/0" || cluster.sent != 0 {
		t.Fatalf("%s: item status/attempts/failure/plans/holds = %s and %d sends, want queued/0/-/0/0 and none",
			when, got, cluster.sent)
	}
}

// A treasury that cannot pay a consolidation's fee and stay rent-exempt once had every sweep signed, refused, expired
// and planned again for good; the sweeps now wait, named once, until the treasury is funded.
func TestASolanaTreasuryThatCannotPayAConsolidationFeeHoldsItsSweeps(t *testing.T) {
	for _, test := range []struct {
		name     string
		lamports uint64
	}{
		{"at its rent-exempt minimum, drained by payouts", solanaRentFloor},
		{"never funded", 0},
		{"a lamport short of the floor and one fee", solanaRentFloor + solanaConsolidationFee - 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSolanaSweepFixture(t, models.AssetStandardNative, true)
			f.node.lamports[f.deposit.address] = big.NewInt(10_000_000_000)
			cluster := &agaveCluster{lamports: map[string]uint64{f.deposit.address: 10_000_000_000}}
			f.fundTreasury(cluster, test.lamports)
			logs := captureSolanaLaneLog(t)
			f.asRuntimeLane(t, cluster, func() {
				for pass := 1; pass <= 3; pass++ {
					f.lanePass(t)
				}
				f.requireSweepUntouched(t, "while the treasury is short", cluster)
				shortfall := solanaRentFloor + solanaConsolidationFee - test.lamports
				logged := logs.String()
				if strings.Count(logged, "cannot pay a consolidation's fee above its rent-exempt minimum") != 1 ||
					!strings.Contains(logged, fmt.Sprintf("shortfall=%d", shortfall)) ||
					!strings.Contains(logged, "next_step=") || !strings.Contains(logged, "DepositsNotSwept") {
					t.Fatalf("the wait is not named once with its shortfall %d and next step:\n%s", shortfall, logged)
				}

				// What a payout of everything ready leaves: the floor and one consolidation's fee.
				f.fundTreasury(cluster, solanaRentFloor+solanaConsolidationFee)
				f.lanePass(t)
			})
			if cluster.sent != 1 || len(cluster.refused) != 0 || cluster.lamports[f.deposit.address] != 0 ||
				cluster.lamports[f.treasury.address] != solanaRentFloor+10_000_000_000 {
				t.Fatalf("once funded: %d sends, refusals %q, deposit %d and treasury %d lamports; want the 10 SOL "+
					"swept at once", cluster.sent, cluster.refused, cluster.lamports[f.deposit.address],
					cluster.lamports[f.treasury.address])
			}
			if !strings.Contains(logs.String(), "can pay a consolidation's fee again: its sweeps resume") {
				t.Fatalf("the wait's end is not named:\n%s", logs.String())
			}
		})
	}
}

// Another customer's deposit address on the fixture's network, paid 10 SOL.
func (f *solanaSweepFixture) anotherDepositWallet(t *testing.T) *solanaSweepKey {
	t.Helper()
	key := newSolanaSweepKey(t)
	walletID, depositID := uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 2, 'm/44''/501''/0''/0/2', now(), now())`, walletID, key.address, f.metaID)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts, next_attempt_at, requested_by, completed_at,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, 'solana_base58', 'solana_base58', ?, 'active', 'completed',
			now() - interval '2 minutes', 10, NULL, 'fee-payer-test', now() - interval '2 minutes',
			now() - interval '3 minutes', now() - interval '2 minutes')`,
		depositID, f.blockchainID, walletID, "fee-payer-"+depositID.String(), key.address)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id,
			allowlist_revision, created_at)
		VALUES (?, ?, ?, 1, now() - interval '3 minutes')`, depositID, f.blockchainID, f.nativeAsset)
	f.creditWallet(t, walletID, key.address, f.nativeAsset, "10")
	f.node.lamports[key.address] = big.NewInt(10_000_000_000)
	f.resolver.keys[key.address] = key
	return key
}

// A consolidation already held for is a fee the treasury will pay too: the next waits its turn rather than sign.
func TestASolanaSweepWaitsForTheFeesOtherSweepsHold(t *testing.T) {
	t.Parallel()
	f := newSolanaSweepFixture(t, models.AssetStandardNative, true)
	f.anotherDepositWallet(t)
	f.fundTreasury(nil, solanaRentFloor+2*solanaConsolidationFee-1)
	held := func() int64 {
		return f.scalar(t, `SELECT count(*) FROM evm_sweep_fee_reservations
			WHERE blockchain_id = ? AND status = 'active'`, f.blockchainID)
	}
	f.lanePass(t)
	f.lanePass(t)
	if got, plans := held(), f.scalar(t, `SELECT count(*) FROM evm_sweep_native_plans
		WHERE blockchain_id = ?`, f.blockchainID); got != 1 || plans != 1 {
		t.Fatalf("%d active holds and %d plans, want one sweep held and the other waiting unplanned", got, plans)
	}
	f.fundTreasury(nil, solanaRentFloor+2*solanaConsolidationFee)
	if err := f.worker.ReserveNext(context.Background()); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if got := held(); got != 2 {
		t.Fatalf("%d active holds once the treasury can pay both fees, want 2", got)
	}
}

// The first sweep of a mint also pays the treasury's token account rent, so it waits until that is there too.
func TestAFirstSolanaTokenSweepWaitsForTheTreasurysTokenAccountRent(t *testing.T) {
	t.Parallel()
	f := newSolanaSweepFixture(t, models.AssetStandardSolanaSPL, false)
	need := solanaRentFloor + solanaConsolidationFee + uint64(solanaSweepFixtureRent)
	f.fundTreasury(nil, need-1)
	reserved := func() string {
		return f.text(t, `SELECT status FROM evm_sweep_items WHERE blockchain_id = ? AND chain_asset_id = ?`,
			f.blockchainID, f.tokenAsset)
	}
	f.lanePass(t)
	if got := reserved(); got != "queued" || f.broadcaster.calls != 0 {
		t.Fatalf("a treasury a lamport short of the fee and the rent: item %s, %d sends; want it waiting",
			got, f.broadcaster.calls)
	}
	f.fundTreasury(nil, need)
	if err := f.worker.ReserveNext(context.Background()); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if got := reserved(); got != "reserved" {
		t.Fatalf("a treasury that can pay the fee and the rent: item %s, want it reserved", got)
	}
}
