package chains

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	chainsolana "fiatless/internal/chainsync/solana"
	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	tronruntime "fiatless/internal/chainsync/tron/runtime"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/testutil"
	solana_client "fiatless/pkg/blockchains/solana/client"
)

// TestExistingWalletsAreEnrolledByTheComposedHistoryTask is the reachability
// proof for the cutover half of this lane, on the two chains whose history is
// composed by this package.
//
// A deposit address that already existed when a chain's canonical runtime was
// switched on is enrolled by NOTHING unless the history task does it. New
// allocations go through the ActivationHook; a pre-cutover wallet has no
// allocation left to hook. It simply sits at history_sync_status = 'pending'
// forever, and because every consolidation query requires 'completed', its
// balance is permanently unsweepable — with no error, no unhealthy task, and no
// way to tell it apart from a wallet whose history genuinely has not run yet.
//
// So this drives the REAL composed task closure. Nothing is injected: the lane
// is built by the runtime's own LoadAssets, the drain is the one HistoryTask
// schedules, and the only stand-in is the node itself, which answers over HTTP.
func TestExistingWalletsAreEnrolledByTheComposedHistoryTask(t *testing.T) {
	for _, testCase := range []struct {
		name string
		// build returns a chain module with its history lane composed for real,
		// plus the network it was composed for and the pre-cutover wallet.
		build func(*testing.T, *gorm.DB) (task func(context.Context) error, wallet uuid.UUID)
		// refusalCode, when set, is the family's own permanent refusal to CERTIFY
		// this wallet — an outcome that is still terminal, still enrolled and still
		// reported, but not 'completed'. It is set only where the family can prove
		// no floor for an address this deployment never allocated.
		refusalCode string
	}{
		{name: "bitcoin", build: composedBitcoinHistory},
		// Every Etherscan query is sorted ascending from a start block no
		// production caller sets, so the requested floor is genesis and "nothing
		// older exists" is indistinguishable from "my account index starts later".
		// Etherscan publishes no index-depth number to hold it to, and unlike
		// Solana there is no operator attestation past it, so an imported EVM
		// address is refused. The wallet ALLOCATED by this deployment carries the
		// checkpoint position it was activated at and completes normally — that
		// half is TestAllocatingAWalletEnqueuesAndCompletesItsHistory/evm.
		{name: "evm", build: composedEVMHistory,
			refusalCode: "history_evm_untrusted_floor"},
		{name: "solana", build: composedSolanaHistory},
		{name: "tron", build: composedTronHistory},
		{name: "xrpl", build: composedXRPLHistory},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			task, walletID := testCase.build(t, db)

			ctx := context.Background()
			// One cycle enrolls the wallet; the next drains its single empty page.
			// Both go through the same production closure. A family that refuses to
			// certify reports that refusal from the cycle that persisted it; that is
			// the result, not a broken test.
			for cycle := 0; cycle < 4; cycle++ {
				err := task(ctx)
				if err != nil && testCase.refusalCode == "" {
					t.Fatalf("history cycle %d: %v", cycle, err)
				}
			}

			var deposit models.DepositWallet
			if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
				t.Fatalf("read the deposit wallet: %v", err)
			}
			switch {
			case testCase.refusalCode != "":
				if deposit.HistorySyncStatus == models.DepositHistorySyncStatusCompleted {
					t.Fatal("an imported wallet whose floor nothing can vouch for was " +
						"certified complete; nothing ever re-runs a completed wallet, so " +
						"deposits below the index's real floor are missed permanently")
				}
				if deposit.HistorySyncStatus != models.DepositHistorySyncStatusFailed {
					t.Fatalf("an imported wallet is %q after four history cycles; a refusal "+
						"that never lands on the row leaves it cycling instead of reaching "+
						"an operator", deposit.HistorySyncStatus)
				}
				// The reason has to be ACTIONABLE and final. An operator reading it
				// must learn what to do, or they will retry a refusal that can never
				// change its mind.
				if deposit.HistorySyncFailureCode == nil ||
					*deposit.HistorySyncFailureCode != testCase.refusalCode {
					t.Fatalf("failure code = %v, want the adapter's own refusal %q",
						deposit.HistorySyncFailureCode, testCase.refusalCode)
				}
				if deposit.HistorySyncFailureRetryable == nil || *deposit.HistorySyncFailureRetryable {
					t.Fatalf("failure retryable = %v; asking the same provider the same "+
						"unanswerable question again cannot change the answer",
						deposit.HistorySyncFailureRetryable)
				}
			case deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted:
				var jobs []models.HistoryBackfillJob
				_ = db.Where("deposit_wallet_id = ?", walletID).Find(&jobs).Error
				t.Fatalf("a pre-cutover wallet is still %q after four history cycles "+
					"(jobs: %d); every consolidation query requires 'completed', so this "+
					"address would never be swept and nothing would say so",
					deposit.HistorySyncStatus, len(jobs))
			}

			// Restart. The enrollment pass holds no in-memory memo — it asks the
			// database which wallets still need history — so running the composed
			// closure again IS what a restarted replica does. A pass that enrolled
			// the wallet a second time would give it a second job at a second
			// frozen boundary, and the two would import the same transactions into
			// the same ledger.
			for cycle := 0; cycle < 2; cycle++ {
				if err := task(ctx); err != nil {
					t.Fatalf("post-restart history cycle %d: %v", cycle, err)
				}
			}
			var jobs []models.HistoryBackfillJob
			if err := db.Where("deposit_wallet_id = ?", walletID).Find(&jobs).Error; err != nil {
				t.Fatalf("read the wallet's history jobs: %v", err)
			}
			if len(jobs) != 1 {
				t.Fatalf("the wallet carries %d history jobs after a restart, want exactly 1: "+
					"a second enrollment imports the same transactions twice", len(jobs))
			}
		})
	}
}

// TestResumingAFailedWalletReachesTheSameComposedLane closes the operability
// half. A failed history is otherwise permanent: the wallet's row says 'failed',
// the worker claims only ('pending','running'), and migration 8's trigger
// refuses every update to a terminal job. The operator action clears the failure
// and NOTHING else — this proves the running lane then picks the wallet up on
// its own, at a new generation, without the operator composing anything.
//
// Every state here is reached by the code that reaches it in production. The
// failure is a real refusal from the adapter (an RPC whose block store starts
// above the configured floor), written by the worker's own Fail path; the resume
// is ops.ResumeWalletHistory, the command an operator actually runs. An earlier
// version of this test hand-wrote history_sync_status='failed' over a wallet
// whose job had COMPLETED — a pair of rows no writer in this system can produce,
// and one that happens to be the single arrangement in which the old completion
// arithmetic worked. It passed while the resume path was broken.
func TestResumingAFailedWalletReachesTheSameComposedLane(t *testing.T) {
	for _, testCase := range []struct {
		name string
		// build composes the family's real history lane and hands back switches
		// that break and repair its PROVIDER. Nothing about the failure is
		// hand-written: each family fails through its own adapter's refusal, on
		// the fault that family actually suffers.
		build func(*testing.T, *gorm.DB) (
			task func(context.Context) error, wallet uuid.UUID, breakIt, repair func())
		failureCode string
	}{
		// An address index that claims a confirmed transaction count it does not
		// serve — a truncated or half-reindexed Esplora.
		{name: "bitcoin", build: faultedBitcoinHistory,
			failureCode: "history_bitcoin_incomplete_enumeration"},
		// An expired or rotated Etherscan key. Etherscan answers a bad key with
		// HTTP 200 and a NOTOK envelope, so it is permanent and looks ordinary.
		{name: "evm", build: faultedEVMHistory,
			failureCode: "history_evm_credentials_invalid"},
		// An RPC whose block store starts above the range the lane must import.
		{name: "solana", build: faultedSolanaHistory,
			failureCode: "history_solana_ledger_floor_incomplete"},
		// Tronscan reporting more rows than it serves: a contradiction inside one
		// provider's own answers, which no amount of retrying resolves.
		{name: "tron", build: faultedTronHistory,
			failureCode: "history_tron_coverage_incomplete"},
		// A pruned rippled reporting a NARROWED searched range instead of failing.
		{name: "xrpl", build: faultedXRPLHistory,
			failureCode: "history_xrpl_range_incomplete"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			task, walletID, breakProvider, repairProvider := testCase.build(t, db)
			ctx := context.Background()

			breakProvider()
			for cycle := 0; cycle < 12; cycle++ {
				// The failing cycle returns the failure it persisted; that is the
				// report, not a broken test.
				_ = task(ctx)
			}

			var deposit models.DepositWallet
			if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
				t.Fatalf("read the deposit wallet: %v", err)
			}
			if deposit.HistorySyncStatus != models.DepositHistorySyncStatusFailed {
				t.Fatalf("a wallet whose provider cannot serve its range is %q, want failed",
					deposit.HistorySyncStatus)
			}
			if deposit.HistorySyncFailureCode == nil ||
				*deposit.HistorySyncFailureCode != testCase.failureCode {
				t.Fatalf("failure code = %v, want the adapter's own refusal %q",
					deposit.HistorySyncFailureCode, testCase.failureCode)
			}

			// Measured: all five families enrol exactly ONE stream in this fixture,
			// because each seeds a native asset only. The counting below is written
			// per GENERATION rather than assuming one job anyway, so a chain whose
			// allowlist carries a token stream does not silently break it — but
			// streams > 1 is NOT exercised here, and claiming otherwise would be a
			// coverage claim this fixture does not support.
			failedJobs := jobsOf(t, db, walletID)
			streams := len(failedJobs)
			if streams == 0 {
				t.Fatal("the wallet carries no history jobs, so it never enrolled and " +
					"the failure above is not the one this test is about")
			}
			for _, job := range failedJobs {
				if job.Generation != 1 {
					t.Fatalf("generations %v before any resume, want all 1",
						jobGenerations(failedJobs))
				}
				if job.Status != models.HistoryBackfillJobStatusFailed {
					t.Fatalf("job statuses = %v, want every stream genuinely failed",
						jobStatuses(failedJobs))
				}
			}

			// A failed wallet must NOT be re-enrolled on its own — that would retry
			// a permanent provider fault forever, unattended.
			if err := task(ctx); err != nil {
				t.Fatalf("history cycle over a failed wallet: %v", err)
			}
			if jobs := jobsOf(t, db, walletID); len(jobs) != streams {
				t.Fatalf("history jobs = %d after a failure, want the %d failed streams "+
					"left alone until an operator decides", len(jobs), streams)
			}

			// The operator repairs the provider and runs the real command.
			repairProvider()
			if _, err := ops.ResumeWalletHistory(ctx, db, ops.ResumeHistoryRequest{
				DepositWalletID: walletID, Operator: "operator",
				Reason: "provider repaired",
			}); err != nil {
				t.Fatalf("fiatless history-resume: %v", err)
			}
			for cycle := 0; cycle < 12; cycle++ {
				if err := task(ctx); err != nil {
					t.Fatalf("history cycle %d after resume: %v", cycle, err)
				}
			}

			jobs := jobsOf(t, db, walletID)
			if len(jobs) != 2*streams {
				t.Fatalf("jobs = %d, generations %v; a resumed wallet must take a NEW "+
					"generation of all %d streams because terminal jobs are immutable "+
					"by trigger", len(jobs), jobGenerations(jobs), streams)
			}
			for _, job := range jobs {
				switch job.Generation {
				case 1:
					// The failed generation is deliberately still there: it is the
					// evidence of what went wrong, and it is exactly what the
					// completion arithmetic must not mistake for unfinished work.
					if job.Status != models.HistoryBackfillJobStatusFailed {
						t.Fatalf("generation 1 statuses = %v, want the failure preserved",
							jobStatuses(jobs))
					}
				case 2:
					if job.Status != models.HistoryBackfillJobStatusCompleted {
						t.Fatalf("generation 2 statuses = %v, want the resumed streams "+
							"completed", jobStatuses(jobs))
					}
				default:
					t.Fatalf("unexpected generation %d (all: %v)",
						job.Generation, jobGenerations(jobs))
				}
			}
			if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
				t.Fatalf("read the deposit wallet: %v", err)
			}
			if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
				t.Fatalf("a resumed wallet that imported its whole history is %q, want "+
					"completed; the terminal generation an operator repaired is not "+
					"unfinished work, and counting it as such leaves the wallet "+
					"permanently unsweepable with nothing reporting it",
					deposit.HistorySyncStatus)
			}
		})
	}
}

// The five provider faults. Each is the fault that family actually suffers, and
// each is REPAIRABLE, because the property under test is that an operator's
// repair plus one audited command puts the wallet back on the running lane.

func faultedBitcoinHistory(t *testing.T, db *gorm.DB) (
	func(context.Context) error, uuid.UUID, func(), func()) {
	t.Helper()
	claimed := &atomic.Int64{}
	task, walletID := composedBitcoinHistoryCounting(t, db, claimed)
	return task, walletID,
		func() { claimed.Store(1) }, func() { claimed.Store(0) }
}

func faultedEVMHistory(t *testing.T, db *gorm.DB) (
	func(context.Context) error, uuid.UUID, func(), func()) {
	t.Helper()
	task, walletID, rejectKey := composedEVMHistoryDisagreeing(t, db)
	// A wallet THIS deployment allocated, which is what allocation records: the
	// checkpoint position it activated the address at. Without it the EVM adapter
	// refuses to certify any terminal page, and this test would assert that
	// refusal instead of the fault it is about — an expired Etherscan key, which
	// an operator CAN repair. The imported wallet that carries no floor has its
	// own case in TestExistingWalletsAreEnrolledByTheComposedHistoryTask.
	if err := db.Exec(`
		UPDATE deposit_wallets SET history_floor_position = 0 WHERE id = ?
	`, walletID).Error; err != nil {
		t.Fatalf("record the allocated wallet's history floor: %v", err)
	}
	return task, walletID,
		func() { rejectKey.Store(true) }, func() { rejectKey.Store(false) }
}

func faultedSolanaHistory(t *testing.T, db *gorm.DB) (
	func(context.Context) error, uuid.UUID, func(), func()) {
	t.Helper()
	// Attested, so the imported-wallet refusal passes and this test gets the
	// failure it is actually about: the node's BLOCK store not reaching the range.
	// The two are different questions and this one asserts the second.
	task, walletID, ledgerFloor := composedSolanaHistoryOnNode(t, db, true)
	return task, walletID,
		func() { ledgerFloor.Store(500_000_000) }, func() { ledgerFloor.Store(0) }
}

func faultedTronHistory(t *testing.T, db *gorm.DB) (
	func(context.Context) error, uuid.UUID, func(), func()) {
	t.Helper()
	task, walletID, claimedTotal := composedTronHistoryClaiming(t, db)
	return task, walletID,
		func() { claimedTotal.Store(1) }, func() { claimedTotal.Store(0) }
}

func faultedXRPLHistory(t *testing.T, db *gorm.DB) (
	func(context.Context) error, uuid.UUID, func(), func()) {
	t.Helper()
	task, walletID, pruned := composedXRPLHistoryNarrowing(t, db)
	return task, walletID,
		func() { pruned.Store(true) }, func() { pruned.Store(false) }
}

// TestAFailedStreamNeverMarksAWalletSynchronized is the other side of the same
// arithmetic, and the reason "no job can still make progress" is the wrong
// question to ask.
//
// A wallet with two streams can genuinely reach this state: stream A fails
// permanently, an operator resumes the wallet, and stream B — still leased from
// before the failure — tries to finish afterwards. At that moment the wallet is
// 'pending' and one of its streams has a terminal failure nobody repaired. If
// completion asked only whether any job can still make progress, B's success
// would publish the wallet as fully read while A's history was never imported —
// and 'completed' is permanent: no job re-runs and every consolidation query
// treats the flag as proof.
//
// Since 2026-09-15 the resume supersedes the failed generation's live jobs, B
// included: its lease is gone, its completion is refused as a lost lease, and
// the fresh generation re-walks both streams. The completion arithmetic behind
// this test still stands for a completion that lands before the resume.
//
// Every transition below is a real store call. Two streams on one asset stand in
// for EVM's native/token pair, which is the shipped shape of a multi-stream
// chain.
func TestAFailedStreamNeverMarksAWalletSynchronized(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	ctx := context.Background()
	networkID := constants.GetSolanaBlockchainID(models.SolanaDevnet)
	seedHistoryNetwork(t, db, networkID, "solana-streams", "Solana Devnet",
		models.BlockchainNetwork(models.SolanaDevnet), 9)
	walletID := seedActiveDepositWallet(t, db, networkID, "solana_base58", solanaTestAddress)
	seedHistoryCheckpoint(t, db, networkID, chainsolana.Stream, solanaTestBlockHash)

	keys := []historybackfill.AdapterKey{
		{BlockchainID: networkID, Provider: "test_provider", Stream: "stream_one"},
		{BlockchainID: networkID, Provider: "test_provider", Stream: "stream_two"},
	}
	enqueuer, err := historybackfill.NewActivationEnqueuer(historybackfill.ActivationPlan{
		BlockchainID: networkID, CheckpointStream: chainsolana.Stream,
		CheckpointMaxAge: time.Hour, MaxAttempts: 5,
		Streams: []historybackfill.StreamPlan{
			{Provider: keys[0].Provider, Stream: keys[0].Stream,
				AssetStandards: []models.AssetStandard{models.AssetStandardNative}},
			{Provider: keys[1].Provider, Stream: keys[1].Stream,
				AssetStandards: []models.AssetStandard{models.AssetStandardNative}},
		},
	})
	if err != nil {
		t.Fatalf("compose a two-stream activation plan: %v", err)
	}
	store, err := historybackfill.NewSQLStore(db, refusingPageWriter{})
	if err != nil {
		t.Fatalf("compose the history store: %v", err)
	}
	if _, err := enqueuer.EnqueueExistingWallets(ctx, db, []uuid.UUID{networkID}, 5); err != nil {
		t.Fatalf("enroll the wallet: %v", err)
	}
	if jobs := jobsOf(t, db, walletID); len(jobs) != 2 {
		t.Fatalf("enrolled %d streams, want 2", len(jobs))
	}

	failing, err := store.Claim(ctx, "worker-a", keys, time.Minute)
	if err != nil {
		t.Fatalf("claim the first stream: %v", err)
	}
	surviving, err := store.Claim(ctx, "worker-b", keys, time.Minute)
	if err != nil {
		t.Fatalf("claim the second stream: %v", err)
	}
	if err := store.Fail(ctx, *failing, historybackfill.SafeError{
		Code: "history_test_permanent", PublicMessage: "Provider cannot serve this range.",
	}); err != nil {
		t.Fatalf("fail the first stream: %v", err)
	}
	if _, err := ops.ResumeWalletHistory(ctx, db, ops.ResumeHistoryRequest{
		DepositWalletID: walletID, Operator: "operator", Reason: "investigating",
	}); err != nil {
		t.Fatalf("fiatless history-resume: %v", err)
	}
	// The stream that was already in flight tries to finish now, against a
	// wallet the operator has just put back to 'pending'. The resume superseded
	// it, so the completion cannot land.
	if err := store.Complete(ctx, *surviving); !errors.Is(err, historybackfill.ErrLeaseLost) {
		t.Fatalf("completing the superseded stream: err = %v, want the lost lease", err)
	}
	var survivingStatus string
	if err := db.Raw(`SELECT status FROM history_backfill_jobs WHERE id = ?`, surviving.ID).
		Scan(&survivingStatus).Error; err != nil || survivingStatus != "cancelled" {
		t.Fatalf("the in-flight stream is %q after the resume, %v; want cancelled", survivingStatus, err)
	}

	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus == models.DepositHistorySyncStatusCompleted {
		t.Fatalf("the wallet is %q while stream %s is terminally failed and was never "+
			"re-run; every consolidation query would now treat this address as fully "+
			"read", deposit.HistorySyncStatus, failing.Stream)
	}
}

// refusingPageWriter satisfies the store's constructor for tests that drive
// leasing and completion only. Committing a page through it is a bug, so it says
// so rather than silently succeeding.
type refusingPageWriter struct{}

func (refusingPageWriter) WriteHistoryPage(
	context.Context, *gorm.DB, historybackfill.Job, historybackfill.Page,
) error {
	return errors.New("this test must not commit a history page")
}

func jobsOf(t *testing.T, db *gorm.DB, walletID uuid.UUID) []models.HistoryBackfillJob {
	t.Helper()
	var jobs []models.HistoryBackfillJob
	if err := db.Where("deposit_wallet_id = ?", walletID).
		Order("generation, stream").Find(&jobs).Error; err != nil {
		t.Fatalf("read history jobs: %v", err)
	}
	return jobs
}

func jobGenerations(jobs []models.HistoryBackfillJob) []int64 {
	out := make([]int64, 0, len(jobs))
	for _, job := range jobs {
		out = append(out, job.Generation)
	}
	return out
}

func jobStatuses(jobs []models.HistoryBackfillJob) []string {
	out := make([]string, 0, len(jobs))
	for _, job := range jobs {
		out = append(out, string(job.Status))
	}
	return out
}

// composedSolanaHistory composes the Solana history lane through the chain
// module's own code and returns its real task body, backed by a full archive.
func composedSolanaHistory(
	t *testing.T, db *gorm.DB,
) (func(context.Context) error, uuid.UUID) {
	t.Helper()
	task, walletID, _ := composedSolanaHistoryOnNode(t, db, true)
	return task, walletID
}

// composedSolanaHistoryOnNode also hands back the node's block-store floor, so a
// test can make the RPC unable to serve the wallet's range and get the adapter's
// real refusal rather than a hand-written failure row.
//
// The lane is composed where the runtime composes it, through LoadAssets, so
// what this drives is what an allowlist adoption rebuilds — not a second
// composition written for the test.
func composedSolanaHistoryOnNode(
	t *testing.T, db *gorm.DB, attestRetention bool,
) (func(context.Context) error, uuid.UUID, *atomic.Int64) {
	t.Helper()
	networkID := constants.GetSolanaBlockchainID(models.SolanaDevnet)
	seedHistoryNetwork(t, db, networkID, "solana-history", "Solana Devnet",
		models.BlockchainNetwork(models.SolanaDevnet), 9)
	walletID := seedActiveDepositWallet(t, db, networkID, "solana_base58", solanaTestAddress)
	seedHistoryCheckpoint(t, db, networkID, chainsolana.Stream, solanaTestBlockHash)

	// Slot 0 is a full archive, which is what the default floor demands.
	ledgerFloor := &atomic.Int64{}
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string `json:"method"`
			ID     any    `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		result := "[]"
		if request.Method == "getFirstAvailableBlock" {
			result = strconv.FormatInt(ledgerFloor.Load(), 10)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + result + `}`))
	}))
	t.Cleanup(node.Close)

	runtimeConfig := solanaruntime.Config{
		HistoryMaximumAttempts: 5,
		History:                historybackfill.DefaultConfig(),
		// These wallets are IMPORTED — pre-cutover addresses this deployment
		// never allocated — so they carry no activation floor and the adapter
		// refuses to certify them from a provider's short page. The operator's
		// retention attestation is the way through, and setting it here is what
		// this fixture is asserting an operator would have done.
		//
		// TestAnImportedSolanaWalletIsRefusedWithoutARetentionAttestation covers
		// the other side: unset, the same wallet is refused.
		HistoryAddressIndexRetentionAttested: attestRetention,
	}
	// The chain module still owns the sources — its own client, so the backfill
	// and the live scanner cannot starve each other — and hands them to the
	// runtime, which composes the lane against the decoder it just loaded.
	chain := &solanaChain{
		cfg: solanaConfig{
			Mode: config.ModeTestnet, NodeUrl: node.URL, RPS: 50, Canonical: runtimeConfig,
		},
		deps: Deps{DB: db},
	}
	discovery, blocks, err := chain.historySources()
	if err != nil {
		t.Fatalf("compose the Solana history sources: %v", err)
	}
	assets, err := solanaruntime.LoadAssets(context.Background(), db, solanaruntime.Network{
		BlockchainID: networkID, HistoryDiscovery: discovery, HistoryBlocks: blocks,
	}, runtimeConfig)
	if err != nil {
		t.Fatalf("compose the Solana history lane: %v", err)
	}
	if assets.History == nil {
		t.Fatal("the composed Solana history lane produced no task")
	}
	history := assets.History
	return func(ctx context.Context) error {
		return history.Drain(ctx, db, []uuid.UUID{networkID})
	}, walletID, ledgerFloor
}

// composedXRPLHistory does the same for XRPL.
func composedXRPLHistory(
	t *testing.T, db *gorm.DB,
) (func(context.Context) error, uuid.UUID) {
	t.Helper()
	task, walletID, _ := composedXRPLHistoryNarrowing(t, db)
	return task, walletID
}

// composedXRPLHistoryNarrowing also hands back a switch that makes account_tx
// report a NARROWED searched range, which is how a pruned rippled says it could
// not serve the range it was given — and it says so with a page that is otherwise
// byte for byte the last page of a complete walk.
func composedXRPLHistoryNarrowing(
	t *testing.T, db *gorm.DB,
) (func(context.Context) error, uuid.UUID, *atomic.Bool) {
	t.Helper()
	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)
	seedHistoryNetwork(t, db, networkID, "xrpl-history", "XRPL Testnet",
		models.BlockchainNetwork(models.XRPLTestnet), 6)
	walletID := seedActiveDepositWallet(t, db, networkID, "xrpl_classic", xrplTestAddress)
	seedHistoryCheckpoint(t, db, networkID, chainxrpl.Stream, xrplTestLedgerHash)

	pruned := &atomic.Bool{}
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string           `json:"method"`
			Params []map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		// A node holding the whole range answers with the range it was asked for.
		// Anything narrower is refused by the adapter, which is the point of the
		// completeness check — see historyxrpl.verifySearchedRange.
		min, max := float64(1), float64(1000)
		if len(request.Params) == 1 {
			if value, ok := request.Params[0]["ledger_index_min"].(float64); ok {
				min = value
			}
			if value, ok := request.Params[0]["ledger_index_max"].(float64); ok {
				max = value
			}
		}
		if pruned.Load() {
			// The server holds only recent ledgers and reports the narrowed
			// bounds rather than failing, which is exactly the answer
			// verifySearchedRange exists to refuse.
			min = max
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{
			"transactions": []any{}, "ledger_index_min": min, "ledger_index_max": max,
		}})
	}))
	t.Cleanup(node.Close)

	runtimeConfig := xrplruntime.Config{
		HistoryMaximumAttempts: 5,
		History:                historybackfill.DefaultConfig(),
	}
	chain := &xrplChain{
		cfg: xrplConfig{
			Mode: config.ModeTestnet, NodeUrl: node.URL, RPS: 50, Canonical: runtimeConfig,
		},
		deps: Deps{DB: db},
	}
	discovery, ledgers, err := chain.historySources()
	if err != nil {
		t.Fatalf("compose the XRPL history sources: %v", err)
	}
	assets, err := xrplruntime.LoadAssets(context.Background(), db, xrplruntime.Network{
		BlockchainID: networkID, Reference: xrplruntime.TestnetReference,
		HistoryDiscovery: discovery, HistoryLedgers: ledgers,
	}, runtimeConfig)
	if err != nil {
		t.Fatalf("compose the XRPL history lane: %v", err)
	}
	if assets.History == nil {
		t.Fatal("the composed XRPL history lane produced no task")
	}
	history := assets.History
	return func(ctx context.Context) error {
		return history.Drain(ctx, db, []uuid.UUID{networkID})
	}, walletID, pruned
}

const (
	solanaTestAddress   = "6dmNQ5jwLeLk5REvio1JcMshcbvkYMwy26sJ8pbkvStu"
	solanaTestBlockHash = "3S6nb9RfjNAamP4dNCcVBSGF9M2gGqoHTkQPzGuvSMke"
	xrplTestAddress     = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	xrplTestLedgerHash  = "0x1a00000000000000000000000000000000000000000000000000000000000000"
)

// seedHistoryNetwork writes the durable half a composed history lane reads: the
// network, an activated allowlist revision, its native asset, and the
// confirmation policy the canonical writer refuses every batch without.
func seedHistoryNetwork(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
	code, name string, network models.BlockchainNetwork, decimals int,
) {
	t.Helper()
	now := time.Now().UTC().Add(-time.Second)
	coinID, chainID, assetID := uuid.New(), uuid.New(), uuid.New()
	symbol := strings.ToUpper(code[:3])
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: code + "-" + uuid.NewString(), Name: name,
		Symbol: symbol, IsActive: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed coin: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: code + "-" + uuid.NewString(), Name: name,
		Symbol: symbol, NativeCoinID: &coinID, IsActive: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed chain: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: networkID, ChainID: chainID, Name: name, Symbol: symbol,
		Network: network, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed blockchain: %v", err)
	}
	// A revision is IMMUTABLE once written, so the asset has to be listed in the
	// manifest from the start: the canonical writer refuses any effect whose
	// asset is absent from it, and an empty manifest cannot be repaired later.
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: networkID, Revision: 1,
		Manifest:   datatypes.JSON(nativeManifest(assetID, decimals)),
		AssetCount: 1, ContentHash: "sha256:history-" + networkID.String(),
		CreatedBy: "history-enrollment-test", ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed allowlist revision: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: networkID, AssetKey: "native",
		Standard: models.AssetStandardNative, AmountModel: "atomic_integer",
		Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
		RegisteredRevision: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed native asset: %v", err)
	}
	verified := int64(1)
	if err := db.Omit(clause.Associations).Create(&models.ChainAssetState{
		ChainAssetID: assetID, BlockchainID: networkID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		AllowlistRevision: 1, VerifiedPosition: &verified,
		Verification: datatypes.JSON([]byte(`{"test":true}`)),
	}).Error; err != nil {
		t.Fatalf("seed asset state: %v", err)
	}
	policyID := uuid.New()
	required := int64(1)
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicy{
		ID: policyID, BlockchainID: networkID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CreatedBy: "history-enrollment-test", ChangeReason: "history enrollment fixture",
		ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed confirmation policy: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicyHead{
		BlockchainID: networkID, PolicyID: policyID, PolicyVersion: 1,
		ActivatedBy:      "history-enrollment-test",
		ActivationReason: "history enrollment fixture",
		ActivatedAt:      now, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed confirmation policy head: %v", err)
	}
}

// seedActiveDepositWallet writes a wallet in the state a pre-cutover address is
// actually in: ACTIVE, with an address, and history never started.
func seedActiveDepositWallet(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, addressType, address string,
) uuid.UUID {
	t.Helper()
	now := time.Now().UTC()
	walletID, metaID := uuid.New(), uuid.New()
	// One wallet_meta per network is a schema constraint, and a chain whose Init
	// built a real wallet manager already owns that row. Reusing it is what makes
	// this seeder usable behind a real Provision rather than only beside one.
	var existing models.WalletMeta
	switch err := db.Where("blockchain_id = ?", networkID).First(&existing).Error; {
	case err == nil:
		metaID = existing.ID
	case errors.Is(err, gorm.ErrRecordNotFound):
		if err := db.Omit(clause.Associations).Create(&models.WalletMeta{
			ID: metaID, MainWallet: address, BlockchainID: networkID,
		}).Error; err != nil {
			t.Fatalf("seed wallet meta: %v", err)
		}
	default:
		t.Fatalf("read wallet meta: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: metaID, Index: 1,
		DerivationPath: "m/44'/0'/0'/0/1",
	}).Error; err != nil {
		t.Fatalf("seed wallet: %v", err)
	}
	attachedWalletID, actualType, actualAddress := walletID, addressType, address
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: walletID, ProjectID: admissionProjectID, BlockchainID: networkID,
		ExternalID: "history-" + walletID.String(), RequestedAddressType: addressType,
		ActualAddressType: &actualType, Address: &actualAddress, WalletID: &attachedWalletID,
		Status:            models.DepositWalletStatusActive,
		HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts:       5, CompletedAt: &now,
		RequestedBy: "history-enrollment-test", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed deposit wallet: %v", err)
	}
	var asset struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND asset_key = 'native'
	`, networkID).Scan(&asset).Error; err != nil || asset.ID == uuid.Nil {
		t.Fatalf("read the seeded native asset: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: networkID,
		ChainAssetID: asset.ID, AllowlistRevision: 1, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed requested asset: %v", err)
	}
	return walletID
}

// seedHistoryCheckpoint stands in for the canonical scanner. Enrollment refuses
// a stale, halted or unversioned checkpoint, so these are the values a healthy
// scanner would have written.
func seedHistoryCheckpoint(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, stream, hash string,
) {
	t.Helper()
	now := time.Now().UTC()
	blockHash := hash
	position := int64(1000)
	lag := int64(0)
	if err := db.Omit(clause.Associations).Create(&models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: networkID, Stream: stream,
		NextPosition: position + 1, LastBlockHash: &blockHash, AllowlistRevision: 1,
		Version: 1, ObservedPosition: &position, ObservedHash: &blockHash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: &lag,
	}).Error; err != nil {
		t.Fatalf("seed live checkpoint: %v", err)
	}
}

// nativeManifest is the runtime allowlist entry for one native asset. It is the
// full shape rather than a stub: runtimeassets decodes the manifest with
// DisallowUnknownFields and refuses an entry missing any of these, so a
// shorthand fixture fails inside the loader with a message about the allowlist
// rather than anywhere near what a test is asserting.
func nativeManifest(assetID uuid.UUID, decimals int) []byte {
	entry := map[string]any{
		"asset_id":     assetID.String(),
		"asset_key":    "native",
		"standard":     string(models.AssetStandardNative),
		"amount_model": "atomic_integer",
		"decimals":     decimals,
		"identity":     map[string]any{"kind": "native"},
	}
	encoded, err := json.Marshal([]any{entry})
	if err != nil {
		panic(err)
	}
	return encoded
}

// bitcoinHistoryTestAddress is a signet-shaped P2WPKH address. It never holds
// funds; the index answers about it and the wallet row carries it.
const bitcoinHistoryTestAddress = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"

// composedBitcoinHistory composes Bitcoin's history lane through the real
// startup — env, Init, Provision — and returns its own task closure.
//
// Bitcoin differs from the other two builders here in that Provision seeds the
// network and establishes the checkpoint itself, so nothing about the network
// is hand-written: the frozen boundary the index is held to is the one the
// canonical scanner actually anchored.
func composedBitcoinHistory(
	t *testing.T, db *gorm.DB,
) (func(context.Context) error, uuid.UUID) {
	t.Helper()
	return composedBitcoinHistoryClaiming(t, db, 0)
}

// composedBitcoinHistoryClaiming lets a caller choose what the index says the
// address's confirmed transaction count is, which is the number the walk is
// held to. Anything above what the index actually serves is an incomplete
// provider.
func composedBitcoinHistoryClaiming(
	t *testing.T, db *gorm.DB, claimed int,
) (func(context.Context) error, uuid.UUID) {
	t.Helper()
	counter := &atomic.Int64{}
	counter.Store(int64(claimed))
	task, walletID := composedBitcoinHistoryCounting(t, db, counter)
	return task, walletID
}

// composedBitcoinHistoryCounting is composedBitcoinHistoryClaiming with the
// claimed count LIVE, so a test can make the index incomplete, watch the lane
// refuse, and then repair it — which is what an operator reindexing Esplora
// actually does.
func composedBitcoinHistoryCounting(
	t *testing.T, db *gorm.DB, claimed *atomic.Int64,
) (func(context.Context) error, uuid.UUID) {
	t.Helper()
	chain := provisionedBitcoinChainCounting(t, db, claimed)
	task := chain.bundle.HistoryTask()
	if task == nil {
		t.Fatal("the composed Bitcoin lane produced no history task")
	}
	// After Provision, so the wallet's asset is the one provisioning created.
	networkID := constants.GetBitcoinBlockchainID(models.BitcoinSignet)
	walletID := seedActiveDepositWallet(
		t, db, networkID, "bitcoin_p2wpkh", bitcoinHistoryTestAddress)
	return task.Do, walletID
}

// provisionedBitcoinChainWithIndex runs Bitcoin's real startup against a node
// and an Esplora stub, and returns the provisioned chain module itself so a
// caller can read whichever composed piece it needs.
//
// `claimed` is what the index says the address's confirmed transaction count is
// — the number the completeness proof holds the walk to. Zero is an address with
// no history; anything higher than what the index serves is an incomplete
// provider.
func provisionedBitcoinChainWithIndex(
	t *testing.T, db *gorm.DB, claimed int,
) *bitcoinChain {
	t.Helper()
	counter := &atomic.Int64{}
	counter.Store(int64(claimed))
	return provisionedBitcoinChainCounting(t, db, counter)
}

// provisionedBitcoinChainCounting is provisionedBitcoinChainWithIndex reading the
// claimed count on every request rather than capturing it once.
func provisionedBitcoinChainCounting(
	t *testing.T, db *gorm.DB, claimed *atomic.Int64,
) *bitcoinChain {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
	node := newBitcoinNodeServer(t, bitcoinruntime.SignetReference)
	genesis := bitcoinruntime.SignetReference +
		strings.Repeat("a", 64-len(bitcoinruntime.SignetReference))

	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(path, "/txs/chain") || strings.Contains(path, "/txs/chain/"):
			// An address with no confirmed history: the case where "the lane ran
			// and found nothing" and "the lane never ran" look identical from
			// outside, which is why this is the one worth composing against.
			_, _ = w.Write([]byte(`[]`))
		case strings.HasPrefix(path, "/blocks/tip/height"):
			_, _ = w.Write([]byte(strconv.Itoa(bitcoinNodeTip)))
		case strings.HasPrefix(path, "/block-height/"):
			height, err := strconv.ParseUint(strings.TrimPrefix(path, "/block-height/"), 10, 64)
			if err != nil {
				http.Error(w, "bad height", http.StatusBadRequest)
				return
			}
			// The NODE's hash for that height. An index on another network would
			// answer with its own, which is the whole point of the check: an
			// Esplora URL left at its mainnet default answers truthfully that a
			// signet address has no history.
			_, _ = w.Write([]byte(bitcoinNodeHash(genesis, height)))
		case strings.HasPrefix(path, "/address/"):
			_, _ = w.Write([]byte(`{"chain_stats":{"tx_count":` +
				strconv.FormatInt(claimed.Load(), 10) + `}}`))
		default:
			http.Error(w, "unexpected index path "+path, http.StatusNotFound)
		}
	}))
	t.Cleanup(index.Close)

	chain := newBitcoinContainmentChain(t, db, config.ModeTestnet, node.URL, map[string]string{
		"BITCOIN_HISTORY_INDEX_URL": index.URL,
	})
	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("provision testnet Bitcoin: %v", err)
	}
	return chain
}

// TestAnIncompleteBitcoinIndexNeverMarksAWalletSynchronized is R1's provider
// incompleteness case, and it is also what makes the positive Bitcoin case
// above mean something: it uses the same composed lane and the same assertion,
// and shows the assertion can fail.
//
// The index claims the address has a confirmed transaction and then serves
// none. That is byte for byte what a truncated, throttled or half-reindexed
// response looks like, and accepting it would mark the wallet
// history_sync_status='completed' with its oldest — usually largest — deposits
// never imported. Every consolidation and balance afterwards is computed from
// that, and nothing anywhere reports a problem.
func TestAnIncompleteBitcoinIndexNeverMarksAWalletSynchronized(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	task, walletID := composedBitcoinHistoryClaiming(t, db, 1)

	ctx := context.Background()
	for cycle := 0; cycle < 4; cycle++ {
		// The refusal is the point; a cycle that fails is the lane working.
		_ = task(ctx)
	}

	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus == models.DepositHistorySyncStatusCompleted {
		t.Fatal("a wallet was marked synchronized against an index that served fewer " +
			"transactions than it claims the address has; its oldest deposits would " +
			"never be imported and nothing would say so")
	}
}

// composedEVMHistory composes EVM's history lane through the real startup and
// returns the task closure the schedule would run.
//
// EVM's task lives on the canonical bundle rather than the chain module, so the
// closure is found by name in the schedule the chain publishes — which is also
// the only way a test can be sure the task it drives is the one that runs.
func composedEVMHistory(
	t *testing.T, db *gorm.DB,
) (func(context.Context) error, uuid.UUID) {
	t.Helper()
	task, walletID, _ := composedEVMHistoryDisagreeing(t, db)
	return task, walletID
}

// composedEVMHistoryDisagreeing also hands back a switch that makes the indexer
// reject the API key, so a test gets the adapter's real permanent refusal rather
// than a hand-written failure row.
func composedEVMHistoryDisagreeing(
	t *testing.T, db *gorm.DB,
) (func(context.Context) error, uuid.UUID, *atomic.Bool) {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
	indexerURL, disagree := evmCompositionIndexerDisagreeing(t)
	chain, err := provisionEVMChain(t, db, evmCompositionNode(t), map[string]string{
		"ETHERSCAN_BASE_URL": indexerURL,
	})
	if err != nil {
		t.Fatalf("provision testnet EVM: %v", err)
	}
	var task func(context.Context) error
	for _, scheduled := range chain.Tasks() {
		if scheduled.Name == "canonical-evm-history-backfill" {
			task = scheduled.Do
		}
	}
	if task == nil {
		t.Fatal("the composed EVM schedule carries no history task")
	}
	networkID := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	walletID := seedActiveDepositWallet(
		t, db, networkID, "evm_hex", "0x000000000000000000000000000000000000dEaD")
	return task, walletID, disagree
}

// tronHistoryTestAddress is a base58 Tron address. It never holds funds; the
// discovery answers about it and the wallet row carries it.
const tronHistoryTestAddress = "TQ5NMqJjW8yqvLGCzHqFKZfPjmvSbfLDCF"

// composedTronHistory composes Tron's history lane through the real startup.
//
// Tronscan is the only source that can answer "which blocks has this address
// appeared in" — a Tron node cannot — so a deployment without it composes no
// history lane at all and every wallet stays unsweepable. That makes the stub
// here part of the composition rather than an optional extra.
func composedTronHistory(
	t *testing.T, db *gorm.DB,
) (func(context.Context) error, uuid.UUID) {
	t.Helper()
	task, walletID, _ := composedTronHistoryClaiming(t, db)
	return task, walletID
}

// composedTronHistoryClaiming also hands back the total Tronscan reports, so a
// test can make the index claim rows it never serves — a contradiction inside one
// provider's own answers — and then repair it.
func composedTronHistoryClaiming(
	t *testing.T, db *gorm.DB,
) (func(context.Context) error, uuid.UUID, *atomic.Int64) {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
	claimedTotal := &atomic.Int64{}
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// An address with no transfers, and a total that says so. Tronscan omits
		// `total` unless asked; a walk held to a total of zero with zero rows is
		// the one honest "nothing here" answer the coverage check accepts.
		_ = json.NewEncoder(w).Encode(
			map[string]any{"total": claimedTotal.Load(), "data": []any{}})
	}))
	t.Cleanup(index.Close)

	chain, err := provisionTronChain(t, db,
		startTronCompositionNode(t, tronruntime.NileReference), map[string]string{
			"TRONSCAN_BASE_URL": index.URL,
		})
	if err != nil {
		t.Fatalf("provision testnet Tron: %v", err)
	}
	task := chain.bundle.HistoryTask()
	if task == nil {
		t.Fatal("the composed Tron lane produced no history task")
	}
	networkID := constants.GetTronBlockchainID(models.TronTestnetNile)
	walletID := seedActiveDepositWallet(
		t, db, networkID, "tron_base58", tronHistoryTestAddress)
	return task.Do, walletID, claimedTotal
}

// TestAnImportedSolanaWalletIsRefusedWithoutARetentionAttestation is the other
// side of composedSolanaHistory's attestation, and the reason that fixture sets
// one rather than the default being permissive.
//
// A pre-cutover wallet is an address this deployment never allocated, so nothing
// establishes a position below which the chain is empty. getSignaturesForAddress
// pages newest-first: "no older history" and "my address index stops here" are the
// same short page, and no Solana RPC can be asked which it meant. Certifying it
// marks the wallet 'completed', nothing ever re-runs a completed wallet, and
// deposits below the index's real floor are missed permanently.
//
// The way through is the operator stating their provider retains that index far
// enough back. It is an attestation, not a proof — there is nothing to check it
// against — so what it buys is a named human decision instead of a silent
// assumption. Unset, the honest answer is the refusal below.
func TestAnImportedSolanaWalletIsRefusedWithoutARetentionAttestation(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	task, walletID, _ := composedSolanaHistoryOnNode(t, db, false)

	ctx := context.Background()
	var lastErr error
	for cycle := 0; cycle < 4; cycle++ {
		lastErr = task(ctx)
	}

	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus == models.DepositHistorySyncStatusCompleted {
		t.Fatal("an imported Solana wallet was certified complete with no per-wallet " +
			"floor and no retention attestation; its completion rests on a short page " +
			"nothing can distinguish from a truncated address index")
	}
	// The reason has to be ACTIONABLE. An operator reading it must learn what to
	// do, or they will retry a refusal that can never change its mind.
	if deposit.HistorySyncFailureCode == nil ||
		*deposit.HistorySyncFailureCode != "history_solana_untrusted_floor" {
		t.Fatalf("failure code = %v, want history_solana_untrusted_floor (last cycle: %v)",
			deposit.HistorySyncFailureCode, lastErr)
	}
	if deposit.HistorySyncFailureRetryable == nil || *deposit.HistorySyncFailureRetryable {
		t.Fatalf("failure retryable = %v; this refusal can never change its mind, and a "+
			"retryable answer leaves the wallet cycling instead of reaching an operator",
			deposit.HistorySyncFailureRetryable)
	}
}

// TestSolanaHistoryRetentionAttestationIsRefusedOnMainnet is the mainnet
// containment G1 in docs/V1-DEFINITION-OF-DONE.md calls for.
//
// TestAnImportedSolanaWalletIsRefusedWithoutARetentionAttestation above already
// shows the honest default: an imported wallet with no attestation is refused.
// SOLANA_HISTORY_ADDRESS_INDEX_RETENTION_ATTESTED is the operator's way past
// that refusal, and requireTrustworthyFloor accepts it in place of a proof —
// verifyLedgerFloor's own doc comment concedes it cannot show
// getSignaturesForAddress enumerated the whole range, only that the node's BLOCK
// store reaches far enough. "The residual risk is a wallet marked 'completed'
// whose oldest deposits were never indexed."
//
// That is an acceptable operator judgment call on testnet — it is the only way
// an imported wallet is ever certified there. On mainnet a wallet wrongly marked
// complete becomes sweepable, because 'completed' is the status every sweep
// query requires, while carrying deposits nothing ever enumerated: customer
// money. So the runtime refuses the attestation outright when the network it
// serves is mainnet-beta, the same way this module refuses SOLANA_SWEEP_ENABLED
// and SOLANA_OUTBOUND_ENABLED there. The guard keys on the CAIP-2 reference
// rather than the process mode: the reference is what says the coins are real.
func TestSolanaHistoryRetentionAttestationIsRefusedOnMainnet(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	// New refuses before it reads the node, so a client pointed at a closed port
	// is enough to reach the guard — and proves the refusal needs no network.
	compose := func(attested bool) error {
		_, err := solanaruntime.New(db, solana_client.NewRPC("http://127.0.0.1:1", 50),
			solanaruntime.Network{
				BlockchainID: uuid.New(), Reference: solanaruntime.MainnetReference,
			}, solanaruntime.Config{
				Enabled: true, Owner: "solana-mainnet-attestation-test",
				RequiredConfirmations: 1, MaxReorgDepth: 32,
				HistoryAddressIndexRetentionAttested: attested,
			})
		return err
	}
	err := compose(true)
	if err == nil {
		t.Fatal("mainnet Solana history composed with the retention attestation set")
	}
	for _, required := range []string{
		"SOLANA_HISTORY_ADDRESS_INDEX_RETENTION_ATTESTED=true is refused on mainnet",
		"verifyLedgerFloor",
		"V1-DEFINITION-OF-DONE.md",
	} {
		if !strings.Contains(err.Error(), required) {
			t.Fatalf("the mainnet refusal does not mention %q: %v", required, err)
		}
	}

	// The unattested mainnet path is what makes this non-vacuous: the SAME call,
	// on the same mainnet reference, must compose. A guard that fired on the
	// network alone, forgetting the attestation half, would strand every mainnet
	// Solana deployment with no history lane at all, silently, because this lane
	// has no on/off switch to reveal it.
	if err := compose(false); err != nil {
		t.Fatalf("mainnet Solana refused to compose with the attestation unset: %v", err)
	}
}
