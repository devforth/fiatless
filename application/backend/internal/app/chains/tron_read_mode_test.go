package chains

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/credits"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// TronGrid mainnet's keyless refusal of a block's infos as grpc-go v1.85.0 handed it over, recorded 2026-12-08.
const recordedPlanRefusal = "unexpected HTTP status code received from server: 429 (Too Many Requests); transport: " +
	"received unexpected content-type \"application/octet-stream\"\ndata: \"request credit rate exceeded the " +
	"allowed_credit(300 credits/s), and the query server is suspended for 5 s\\n\""

// A node that answers a block's infos with refusal (nil serves them) and counts how often it is asked.
func planNode(t *testing.T, refusal error) (string, *atomic.Int64) {
	t.Helper()
	var asked atomic.Int64
	refuse := grpc.UnaryInterceptor(func(ctx context.Context, request any, info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler) (any, error) {
		if info.FullMethod == credits.BlockInfosMethod {
			asked.Add(1)
			if refusal != nil {
				return nil, refusal
			}
		}
		return handler(ctx, request)
	})
	return startTronCompositionNode(t, tronruntime.NileReference, refuse), &asked
}

// A JSON-RPC endpoint with no token transfers to tell.
func emptyLogs(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
	}))
	t.Cleanup(server.Close)
	return server.URL + "/jsonrpc"
}

type storedMode struct {
	CreditsPerSecond int    `gorm:"column:credits_per_second"`
	Reason           string `gorm:"column:reason"`
}

func readModes(t *testing.T, db *gorm.DB) []storedMode {
	t.Helper()
	var rows []storedMode
	if err := db.Raw(`SELECT credits_per_second, reason FROM node_read_modes WHERE blockchain_id = ?`,
		chainids.GetTronBlockchainID(models.TronTestnetNile)).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func storeCheap(t *testing.T, db *gorm.DB, limit int) {
	t.Helper()
	testutil.MustExec(t, db, `INSERT INTO node_read_modes (blockchain_id, credits_per_second, reason)
		VALUES (?, ?, 'per_second_limit')`, chainids.GetTronBlockchainID(models.TronTestnetNile), limit)
}

func TestAPlanThatRefusesABlocksInfosForTheirCostStartsTronCheap(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node, asked := planNode(t, status.Error(codes.Unavailable, recordedPlanRefusal))
	chain, err := provisionTronChain(t, db, node, map[string]string{"TRON_NODE_HTTP_URL": emptyLogs(t)})
	if err != nil {
		t.Fatalf("a plan that serves cheap reads left Tron out: %v", err)
	}
	t.Cleanup(func() { _ = chain.Close() })
	if cheap, limit := chain.pacer.Plan(); !cheap || limit != 300 {
		t.Fatalf("Tron reads cheap=%t at %d credits a second, want cheap at the refusal's 300", cheap, limit)
	}
	// One check, never repeated: each refusal stops the whole account.
	if asked.Load() != 1 {
		t.Fatalf("the plan was checked %d times", asked.Load())
	}
	if rows := readModes(t, db); len(rows) != 1 || rows[0] != (storedMode{300, "per_second_limit"}) {
		t.Fatalf("stored modes = %+v", rows)
	}
	requireGaps(t, chain, "Tron reads in cheap mode: the node's plan allows 300 credits a second")
	requireGaps(t, chain, "https://devforth.github.io/fiatless/operate/connect/tron#small-plans")
	requireTask(t, taskNames(chain), "tron-read-mode-")
}

// On a plan that needs cheap reads and no JSON-RPC address, Tron starts in neither mode.
func TestWithoutAJSONRPCAddressACheapPlanLeavesTronOutNamingTheSetting(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node, _ := planNode(t, status.Error(codes.Unavailable, recordedPlanRefusal))
	chain, err := provisionTronChain(t, db, node, nil)
	t.Cleanup(func() { _ = chain.Close() })
	if err == nil || !strings.Contains(err.Error(), "set TRON_NODE_HTTP_URL") || chain.bundle != nil {
		t.Fatalf("Provision = %v, want Tron left out naming TRON_NODE_HTTP_URL", err)
	}
}

func TestAPlanThatServesFullReadsReadsInFullAndClearsTheStoredMode(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	storeCheap(t, db, 500)
	node, _ := planNode(t, nil)
	chain, err := provisionTronChain(t, db, node, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = chain.Close() })
	if cheap, _ := chain.pacer.Plan(); cheap {
		t.Fatal("a plan that served the check still reads cheap")
	}
	if rows := readModes(t, db); len(rows) != 0 {
		t.Fatalf("stored modes = %+v after full reads returned", rows)
	}
	requireGaps(t, chain, "")
}

// A burst, a timeout or a dead node names no limit below the call's cost: the mode it started with stays.
func TestARefusalThatNamesNoLimitBelowTheCallsCostNeverChangesTheMode(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		stored  int
		refusal error
	}{
		"a dead node, stored cheap": {500, status.Error(codes.Unavailable, "transport is closing")},
		"a burst on a large plan, stored full": {0, status.Error(codes.Unavailable, "unexpected HTTP status code "+
			"received from server: 429 (Too Many Requests)\ndata: \"The user exceeds the frequency limit(13500), "+
			"and the query server is suspended for 1 s\"")},
		"a timeout, stored full": {0, status.Error(codes.DeadlineExceeded, "context deadline exceeded")},
	} {
		t.Run(name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			if test.stored > 0 {
				storeCheap(t, db, test.stored)
			}
			node, asked := planNode(t, test.refusal)
			chain, err := provisionTronChain(t, db, node, map[string]string{"TRON_NODE_HTTP_URL": emptyLogs(t)})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = chain.Close() })
			cheap, limit := chain.pacer.Plan()
			if asked.Load() != 1 || cheap != (test.stored > 0) || (cheap && limit != test.stored) {
				t.Fatalf("after %d checks Tron reads cheap=%t at %d", asked.Load(), cheap, limit)
			}
			if rows := readModes(t, db); len(rows) != map[bool]int{false: 0, true: 1}[test.stored > 0] {
				t.Fatalf("stored modes = %+v", rows)
			}
		})
	}
}

// A limit below what cheap reads need (a hostile provider, or one naming requests, not credits) is never stored or
// applied: it would refuse every later call before the node is asked. The check names it instead.
func TestARefusalNamingALimitBelowCheapReadsIsNeverBelieved(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node, asked := planNode(t, status.Error(codes.ResourceExhausted, "The user exceeds the frequency limit(1), and "+
		"the query server is suspended for 1 s"))
	chain, err := provisionTronChain(t, db, node, map[string]string{"TRON_NODE_HTTP_URL": emptyLogs(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = chain.Close() })
	if cheap, _ := chain.pacer.Plan(); cheap || asked.Load() != 1 || len(readModes(t, db)) != 0 {
		t.Fatalf("after one check a limit of 1 left Tron cheap=%t, stored %+v", cheap, readModes(t, db))
	}
	if err := chain.checkPlan(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "limit of 1 credits a second, below the 284") ||
		!strings.Contains(err.Error(), "frequency limit(1)") {
		t.Fatalf("Check again on the same node = %v, want the limit named", err)
	}
}

// A limit of 1 an earlier release stored refuses every call but the check's own: a start or Check again on a node that
// serves full reads clears it.
func TestAStoredLimitBelowCheapReadsIsClearedByTheCheckItWouldRefuse(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	storeCheap(t, db, 1)
	node, asked := planNode(t, nil)
	chain, err := provisionTronChain(t, db, node, nil)
	if err != nil {
		t.Fatalf("a restart on a node that serves full reads: %v", err)
	}
	t.Cleanup(func() { _ = chain.Close() })
	if cheap, _ := chain.pacer.Plan(); cheap || asked.Load() != 1 || len(readModes(t, db)) != 0 {
		t.Fatalf("a restart left Tron cheap=%t after %d checks, stored %+v", cheap, asked.Load(), readModes(t, db))
	}
	storeCheap(t, db, 1)
	testutil.MustExec(t, db, `UPDATE node_read_modes SET check_requested_at = now(), check_requested_by = 'ops@example'`)
	if err := chain.syncPlan(context.Background()); err != nil {
		t.Fatalf("Check again: %v", err)
	}
	if cheap, _ := chain.pacer.Plan(); cheap || asked.Load() != 2 || len(readModes(t, db)) != 0 {
		t.Fatalf("Check again left Tron cheap=%t after %d checks, stored %+v", cheap, asked.Load(), readModes(t, db))
	}
}

// Runs statement on withdrawals with their lifecycle triggers off: a fixture of a payout between signing and its block,
// whose check's refusal would stop its broadcast for the suspension.
func withPayoutTriggersOff(t *testing.T, db *gorm.DB, statement string, values ...any) {
	t.Helper()
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`ALTER TABLE withdrawals DISABLE TRIGGER USER`).Error; err != nil {
			return err
		}
		if err := tx.Exec(statement, values...).Error; err != nil {
			return err
		}
		return tx.Exec(`ALTER TABLE withdrawals ENABLE TRIGGER USER`).Error
	}); err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
}

func seedPayoutBeingSent(t *testing.T, db *gorm.DB) {
	t.Helper()
	networkID := chainids.GetTronBlockchainID(models.TronTestnetNile)
	var assetID uuid.UUID
	if err := db.Raw(`SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`, networkID).
		Row().Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	withPayoutTriggersOff(t, db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
			fee_policy, status, tx_hash, broadcast_at, next_attempt_at, requested_by, kind, external_id)
		VALUES (?, ?, ?, 1, 'address', 'TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7', 'normal', 'broadcast', ?, now(), NULL,
			'tron-read-mode-test', 'payout', 'tron-read-mode-test')`, uuid.New(), networkID, assetID,
		strings.Repeat("ab", 32))
}

func TestThePlanIsNeverCheckedWhileAPayoutIsBeingSent(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node, asked := planNode(t, nil)
	first, err := provisionTronChain(t, db, node, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = first.Close()
	storeCheap(t, db, 500)
	seedPayoutBeingSent(t, db)
	before := asked.Load()
	chain, err := provisionTronChain(t, db, node, map[string]string{"TRON_NODE_HTTP_URL": emptyLogs(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = chain.Close() })
	if asked.Load() != before {
		t.Fatal("the plan was checked while a Tron payout was being sent")
	}
	if cheap, limit := chain.pacer.Plan(); !cheap || limit != 500 {
		t.Fatalf("Tron reads cheap=%t at %d, want the stored cheap mode kept", cheap, limit)
	}

	// The console's Check again waits for the send too, and then runs once.
	testutil.MustExec(t, db, `UPDATE node_read_modes SET check_requested_at = now(), check_requested_by = 'ops@example'`)
	if err := chain.syncPlan(context.Background()); err != nil || asked.Load() != before {
		t.Fatalf("Check again during a send: %v, %d checks", err, asked.Load()-before)
	}
	withPayoutTriggersOff(t, db, `DELETE FROM withdrawals WHERE requested_by = 'tron-read-mode-test'`)
	if err := chain.syncPlan(context.Background()); err != nil || asked.Load() != before+1 {
		t.Fatalf("Check again once the send ended: %v, %d checks", err, asked.Load()-before)
	}
	if cheap, _ := chain.pacer.Plan(); cheap || len(readModes(t, db)) != 0 {
		t.Fatal("a check the node served left Tron cheap")
	}
	if err := chain.syncPlan(context.Background()); err != nil || asked.Load() != before+1 {
		t.Fatalf("a request already answered was checked again: %v", err)
	}
}

// Every replica follows the stored mode within a poll, either way.
func TestEveryReplicaFollowsTheStoredMode(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node, asked := planNode(t, nil)
	chain, err := provisionTronChain(t, db, node, map[string]string{"TRON_NODE_HTTP_URL": emptyLogs(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = chain.Close() })
	storeCheap(t, db, 400)
	if err := chain.syncPlan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if cheap, limit := chain.pacer.Plan(); !cheap || limit != 400 {
		t.Fatalf("after another replica stored cheap mode this one reads cheap=%t at %d", cheap, limit)
	}
	requireGaps(t, chain, "400 credits a second")
	testutil.MustExec(t, db, `DELETE FROM node_read_modes`)
	if err := chain.syncPlan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if cheap, _ := chain.pacer.Plan(); cheap || asked.Load() != 1 {
		t.Fatalf("after full reads returned elsewhere: cheap=%t, %d checks", cheap, asked.Load())
	}
}

// The console's door may ask for a check and nothing else.
func TestTheConsoleMayOnlyAskForACheck(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	storeCheap(t, db, 500)
	console, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, db, testutil.PostgresAdminRole)),
		&gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if pool, err := console.DB(); err == nil {
		t.Cleanup(func() { _ = pool.Close() })
	}
	if err := console.Exec(`UPDATE node_read_modes SET check_requested_at = now(),
		check_requested_by = 'ops@example'`).Error; err != nil {
		t.Fatalf("the console could not ask for a check: %v", err)
	}
	for _, statement := range []string{
		`UPDATE node_read_modes SET credits_per_second = 13500`,
		`DELETE FROM node_read_modes`,
		`INSERT INTO node_read_modes (blockchain_id, credits_per_second, reason) SELECT id, 1, 'daily_credits' FROM blockchains LIMIT 1`,
	} {
		if err := console.Exec(statement).Error; err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("the console ran %q: %v", statement, err)
		}
	}
}

// Payouts and sweeps draw on the credits deposits leave them; nothing else does.
func TestPayoutAndSweepTasksDrawOnTheCreditReserve(t *testing.T) {
	t.Parallel()
	reserved := false
	_ = reserveCredits([]tasks.Task{{Do: func(ctx context.Context) error { reserved = credits.Reserved(ctx); return nil }}})[0].
		Do(context.Background())
	if !reserved {
		t.Fatal("a task reserveCredits wraps ran without the reserve")
	}

	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node, _ := planNode(t, nil)
	chain, err := provisionTronChain(t, db, node, map[string]string{
		"TRON_OUTBOUND_ENABLED": "true", "TRONSCAN_BASE_URL": emptyTronscan(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = chain.Close() })
	if chain.withdrawalWorker == nil || chain.sweepWorker == nil {
		t.Fatal("the fixture composed no payout or sweep lane")
	}
	// Every closure reserveCredits makes runs one function: a task whose Do is that function is wrapped.
	wrapped := reflect.ValueOf(reserveCredits([]tasks.Task{{Do: func(context.Context) error { return nil }}})[0].Do).
		Pointer()
	lanes := map[string]bool{}
	for _, name := range append(chain.withdrawalWorker.TaskNames(chain.cfg.Outbound), outbound.TaskNames(chain.sweepTasks())...) {
		lanes[name] = true
	}
	for _, task := range chain.Tasks() {
		if reserve := reflect.ValueOf(task.Do).Pointer() == wrapped; reserve != lanes[task.Name] {
			t.Errorf("task %s draws on the reserve = %t", task.Name, reserve)
		}
	}
}

// A suspended or spent account refuses every call alike: the mode is written once, and again only when it changes.
func TestARefusalRepeatedOnEveryCallIsWrittenOnce(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node, _ := planNode(t, nil)
	chain, err := provisionTronChain(t, db, node, map[string]string{"TRON_NODE_HTTP_URL": emptyLogs(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = chain.Close() })
	chain.refused(credits.BlockInfosMethod, credits.Refusal{Limit: 300})
	if rows := readModes(t, db); len(rows) != 1 || rows[0] != (storedMode{300, "per_second_limit"}) {
		t.Fatalf("stored modes = %+v", rows)
	}
	// Written again, the row would come back.
	testutil.MustExec(t, db, `DELETE FROM node_read_modes`)
	chain.refused(credits.BlockInfosMethod, credits.Refusal{Limit: 300})
	if rows := readModes(t, db); len(rows) != 0 {
		t.Fatalf("the same refusal was written again: %+v", rows)
	}
	chain.refused(credits.BlockInfosMethod, credits.Refusal{Daily: true})
	if rows := readModes(t, db); len(rows) != 1 || rows[0] != (storedMode{300, "daily_credits"}) {
		t.Fatalf("a spent day after a second's limit stored %+v, want the day named at the same limit", rows)
	}
}
