package chains

import (
	"context"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"

	xrplruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/xrploutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A testnet rippled that also answers the treasury's reserve reads: 25 XRP, one owned object, base 10 plus 2 each.
func xrplReserveTestNode(t *testing.T, reads *atomic.Int64) string {
	t.Helper()
	id, err := strconv.ParseUint(xrplruntime.TestnetReference, 10, 32)
	if err != nil {
		t.Fatalf("parse the XRPL testnet reference: %v", err)
	}
	return xrplTestNodeAnswering(t, map[string]any{"build_version": "2.2.0", "network_id": id},
		func(method string) (any, bool) {
			switch method {
			case "account_info":
				reads.Add(1)
				return map[string]any{"result": map[string]any{
					"account_data": map[string]any{"Sequence": 5, "Balance": "25000000", "OwnerCount": 1},
					"ledger_index": xrplSweepTestHead, "validated": true, "status": "success",
				}}, true
			case "server_state":
				return map[string]any{"result": map[string]any{
					"state": map[string]any{"validated_ledger": map[string]any{
						"reserve_base": 10_000_000, "reserve_inc": 2_000_000,
					}},
					"status": "success",
				}}, true
			}
			return nil, false
		})
}

func taskNamed(scheduled []tasks.Task, name string) (tasks.Task, bool) {
	for _, task := range scheduled {
		if task.Name == name {
			return task, true
		}
	}
	return tasks.Task{}, false
}

// Balances and the treasury funding gate read the reserve whether or not this deployment pays out.
func TestADepositOnlyXRPLNetworkKeepsItsTreasuryReadingFresh(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	var reads atomic.Int64
	chain := &xrplChain{}
	loadXRPLChain(t, chain, db, xrplReserveTestNode(t, &reads),
		map[string]string{"XRPL_OUTBOUND_ENABLED": "false"}, config.ModeTestnet)
	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("provision a deposit-only XRPL network: %v", err)
	}
	if chain.withdrawalWorker != nil {
		t.Fatal("XRPL_OUTBOUND_ENABLED=false composed a payout lane")
	}
	if err := chain.ValidateTasks(chain.Tasks()); err != nil {
		t.Fatalf("the deposit-only schedule failed its own coverage check: %v", err)
	}
	observer, ok := taskNamed(chain.Tasks(), xrploutbound.ReserveObserverTaskName)
	if !ok {
		t.Fatalf("a deposit-only XRPL network schedules no %s", xrploutbound.ReserveObserverTaskName)
	}
	for cycle := 0; cycle < 3; cycle++ {
		if err := observer.Do(context.Background()); err != nil {
			t.Fatalf("observer cycle %d: %v", cycle, err)
		}
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("three cycles read the treasury %d times, want once while the reading is fresh", got)
	}

	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)
	treasury := chain.reserveTreasury(t, db, networkID)
	var reading string
	if err := db.Raw(`
		SELECT xrp_balance_drops || '/' || owner_count || '/' || reserve_base_drops || '/' || reserve_increment_drops
		  FROM xrpl_account_reserves WHERE blockchain_id = ? AND account_address = ?`,
		networkID, treasury).Row().Scan(&reading); err != nil {
		t.Fatalf("the observer recorded no reading for the treasury %s: %v", treasury, err)
	}
	if reading != "25000000/1/10000000/2000000" {
		t.Fatalf("reading = %s, want 25000000/1/10000000/2000000", reading)
	}

	// 100 XRP credited, 10 + 1 * 2 of them the treasury's reserve.
	creditNativeXRP(t, db, networkID, "100")
	available, spendable := nativeXRPBalance(t, db, networkID)
	if available != "88" || !spendable {
		t.Fatalf("native XRP available/spendable = %s/%t, want 88/true", available, spendable)
	}
}

// One reader per composition: the payout lane reads the treasury itself, so no observer is added beside it.
func TestAnIdleXRPLPayoutLaneReadsTheTreasuryOnce(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	var reads atomic.Int64
	chain := &xrplChain{}
	loadXRPLChain(t, chain, db, xrplReserveTestNode(t, &reads), nil, config.ModeTestnet)
	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("provision an XRPL payout lane: %v", err)
	}
	if chain.withdrawalWorker == nil {
		t.Fatal("XRPL_OUTBOUND_ENABLED=true composed no payout lane")
	}
	scheduled := chain.Tasks()
	if _, ok := taskNamed(scheduled, xrploutbound.ReserveObserverTaskName); ok || chain.reserveObserver != nil {
		t.Fatal("an observer was composed beside the payout lane, which reads the treasury itself")
	}
	if err := chain.ValidateTasks(scheduled); err != nil {
		t.Fatalf("the payout schedule failed its own coverage check: %v", err)
	}
	broadcast, ok := taskNamed(scheduled, "canonical-xrpl-withdrawal-broadcast")
	if !ok {
		t.Fatal("the payout lane schedules no broadcast loop")
	}
	for cycle := 0; cycle < 3; cycle++ {
		if err := broadcast.Do(context.Background()); err != nil {
			t.Fatalf("idle cycle %d: %v", cycle, err)
		}
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("three idle cycles read the treasury %d times, want once", got)
	}
}

// Read-only, so mainnet's deposit-only XRPL composes it too.
func TestAMainnetXRPLNetworkComposesTheReserveObserver(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	mainnet := &xrplChain{
		cfg:  xrplConfig{Mode: config.ModeMainnet, NodeUrl: "http://127.0.0.1:1", RPS: 10},
		deps: Deps{DB: db},
	}
	worker, err := mainnet.buildWithdrawalWorker(uuid.New())
	if err != nil || worker != nil {
		t.Fatalf("mainnet with outbound off composed worker=%v err=%v, want neither", worker, err)
	}
	node, err := xrploutbound.NewNodeRPC(mainnet.cfg.NodeUrl, &http.Client{})
	if err != nil {
		t.Fatal(err)
	}
	observer, err := mainnet.buildReserveObserver(uuid.New(), "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", node)
	if err != nil || observer == nil {
		t.Fatalf("mainnet refused the reserve observer: %v", err)
	}
}

func (c *xrplChain) reserveTreasury(t *testing.T, db *gorm.DB, networkID uuid.UUID) string {
	t.Helper()
	var treasury string
	if err := db.Raw(`SELECT main_address FROM chain_signer_bindings WHERE blockchain_id = ?`,
		networkID).Row().Scan(&treasury); err != nil {
		t.Fatalf("read the XRPL treasury binding: %v", err)
	}
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil || mainWallet.GetAddress().String() != treasury {
		t.Fatalf("the bound treasury %s is not the wallet manager's: %v", treasury, err)
	}
	return treasury
}

func creditNativeXRP(t *testing.T, db *gorm.DB, networkID uuid.UUID, amount string) {
	t.Helper()
	if err := db.Exec(`
		WITH account AS (
		    INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id, status, created_at, updated_at)
		    SELECT gen_random_uuid(), blockchain_id, id, 'active', now(), now()
		      FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
		    RETURNING id, blockchain_id, chain_asset_id),
		audit AS (
		    INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		    VALUES (gen_random_uuid(), 'admin_user', 'operator@example.test', 'outbound.balance.adjustment',
		            'ledger_account', gen_random_uuid()::text, '{"safe":true}'::jsonb, now())
		    RETURNING id)
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
			role, source_type, audit_event_id, created_by, effective_at)
		SELECT gen_random_uuid(), account.id, account.blockchain_id, account.chain_asset_id, 'credit',
		       ?::numeric, 'adjustment', 'operator_adjustment', audit.id, 'operator@example.test', now()
		  FROM account, audit`, networkID, amount).Error; err != nil {
		t.Fatalf("credit %s XRP: %v", amount, err)
	}
}

// Read as the API reads it in production.
func nativeXRPBalance(t *testing.T, db *gorm.DB, networkID uuid.UUID) (string, bool) {
	t.Helper()
	var nativeID uuid.UUID
	if err := db.Raw(`SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`,
		networkID).Row().Scan(&nativeID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	var (
		available string
		spendable bool
		found     bool
	)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := repositories.NewSQLExternalAPIStore(runtime, []uuid.UUID{networkID}, nil, nil)
		if err != nil {
			t.Fatalf("build the balance store: %v", err)
		}
		records, err := store.GetLedgerBalances(context.Background(), networkID)
		if err != nil {
			t.Fatalf("read the balances: %v", err)
		}
		for _, record := range records {
			if record.ChainAssetID == nativeID {
				available, spendable, found = record.Available.String(), record.Spendable, true
			}
		}
	})
	if !found {
		t.Fatal("the balances read has no native XRP row")
	}
	return available, spendable
}
