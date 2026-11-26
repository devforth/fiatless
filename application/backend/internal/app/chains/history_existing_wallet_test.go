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

func TestExistingWalletsAreEnrolledByTheComposedHistoryTask(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name  string
		build func(*testing.T, *gorm.DB) (task func(context.Context) error, wallet uuid.UUID)
		// Set where the family refuses to certify an address this deployment never allocated.
		refusalCode string
	}{
		{name: "bitcoin", build: composedBitcoinHistory},
		// Only an address this deployment allocated is certified, so EVM refuses an imported one.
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
			// A refusing family returns its refusal from the cycle that persisted it; that is the result.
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

			// Enrollment keeps no in-memory memo, so rerunning the closure is a restart.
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

func TestResumingAFailedWalletReachesTheSameComposedLane(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name  string
		build func(*testing.T, *gorm.DB) (
			task func(context.Context) error, wallet uuid.UUID, breakIt, repair func())
		failureCode string
	}{
		{name: "bitcoin", build: faultedBitcoinHistory,
			failureCode: "history_bitcoin_incomplete_enumeration"},
		{name: "evm", build: faultedEVMHistory,
			failureCode: "history_evm_node_state_balance_mismatch"},
		{name: "solana", build: faultedSolanaHistory,
			failureCode: "history_solana_ledger_floor_incomplete"},
		{name: "tron", build: faultedTronHistory,
			failureCode: "history_tron_coverage_incomplete"},
		{name: "xrpl", build: faultedXRPLHistory,
			failureCode: "history_xrpl_range_incomplete"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			task, walletID, breakProvider, repairProvider := testCase.build(t, db)
			ctx := context.Background()

			breakProvider()
			for cycle := 0; cycle < 12; cycle++ {
				// The failing cycle returns the failure it persisted; ignoring it is deliberate.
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

			// Every family enrols one stream here; streams > 1 is not exercised.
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

			if err := task(ctx); err != nil {
				t.Fatalf("history cycle over a failed wallet: %v", err)
			}
			if jobs := jobsOf(t, db, walletID); len(jobs) != streams {
				t.Fatalf("history jobs = %d after a failure, want the %d failed streams "+
					"left alone until an operator decides", len(jobs), streams)
			}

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
	task, walletID, node := composedEVMHistoryOnStateNode(t, db)
	// A floor as allocation records it; without one EVM refuses to certify and masks the balance fault.
	if err := db.Exec(`
		UPDATE deposit_wallets SET history_floor_position = 0 WHERE id = ?
	`, walletID).Error; err != nil {
		t.Fatalf("record the allocated wallet's history floor: %v", err)
	}
	return task, walletID,
		func() { node.balance.Store(1) }, func() { node.balance.Store(0) }
}

func faultedSolanaHistory(t *testing.T, db *gorm.DB) (
	func(context.Context) error, uuid.UUID, func(), func()) {
	t.Helper()
	// Attested, so the failure is the block store's range, not the imported-wallet refusal.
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

// Two streams on one asset stand in for EVM's native/token pair.
func TestAFailedStreamNeverMarksAWalletSynchronized(t *testing.T) {
	t.Parallel()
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

func composedSolanaHistory(
	t *testing.T, db *gorm.DB,
) (func(context.Context) error, uuid.UUID) {
	t.Helper()
	task, walletID, _ := composedSolanaHistoryOnNode(t, db, true)
	return task, walletID
}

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
		History: historybackfill.DefaultConfig(),
		// Imported wallets carry no activation floor; the operator's retention attestation is the way through.
		HistoryAddressIndexRetentionAttested: attestRetention,
	}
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

func composedXRPLHistory(
	t *testing.T, db *gorm.DB,
) (func(context.Context) error, uuid.UUID) {
	t.Helper()
	task, walletID, _ := composedXRPLHistoryNarrowing(t, db)
	return task, walletID
}

// A pruned rippled narrows the reported range instead of failing; the page otherwise looks complete.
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
			min = max
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{
			"transactions": []any{}, "ledger_index_min": min, "ledger_index_max": max,
		}})
	}))
	t.Cleanup(node.Close)

	runtimeConfig := xrplruntime.Config{
		History: historybackfill.DefaultConfig(),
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
	// Revisions are immutable and the writer refuses unlisted assets, so the asset is in the manifest from the start.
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

func seedActiveDepositWallet(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, addressType, address string,
) uuid.UUID {
	t.Helper()
	now := time.Now().UTC()
	walletID, metaID := uuid.New(), uuid.New()
	// One wallet_meta per network: reuse the row a real Init already created.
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
		ID: walletID, BlockchainID: networkID,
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

// Full shape: runtimeassets refuses unknown or missing fields.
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

const bitcoinHistoryTestAddress = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"

func composedBitcoinHistory(
	t *testing.T, db *gorm.DB,
) (func(context.Context) error, uuid.UUID) {
	t.Helper()
	return composedBitcoinHistoryClaiming(t, db, 0)
}

func composedBitcoinHistoryClaiming(
	t *testing.T, db *gorm.DB, claimed int,
) (func(context.Context) error, uuid.UUID) {
	t.Helper()
	counter := &atomic.Int64{}
	counter.Store(int64(claimed))
	task, walletID := composedBitcoinHistoryCounting(t, db, counter)
	return task, walletID
}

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

// claimed is the confirmed tx count the index reports; above what it serves is an incomplete provider.
func provisionedBitcoinChainWithIndex(
	t *testing.T, db *gorm.DB, claimed int,
) *bitcoinChain {
	t.Helper()
	counter := &atomic.Int64{}
	counter.Store(int64(claimed))
	return provisionedBitcoinChainCounting(t, db, counter)
}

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
			_, _ = w.Write([]byte(`[]`))
		case strings.HasPrefix(path, "/blocks/tip/height"):
			_, _ = w.Write([]byte(strconv.Itoa(bitcoinNodeTip)))
		case strings.HasPrefix(path, "/block-height/"):
			height, err := strconv.ParseUint(strings.TrimPrefix(path, "/block-height/"), 10, 64)
			if err != nil {
				http.Error(w, "bad height", http.StatusBadRequest)
				return
			}
			// The node's hash: an Esplora left at its mainnet default would truthfully report no signet history.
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

func TestAnIncompleteBitcoinIndexNeverMarksAWalletSynchronized(t *testing.T) {
	t.Parallel()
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

func composedEVMHistory(
	t *testing.T, db *gorm.DB,
) (func(context.Context) error, uuid.UUID) {
	t.Helper()
	task, walletID, _ := composedEVMHistoryOnStateNode(t, db)
	return task, walletID
}

// The node answers each account's state, so the wallet's own state decides its history.
func composedEVMHistoryOnStateNode(
	t *testing.T, db *gorm.DB,
) (func(context.Context) error, uuid.UUID, *stateNode) {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
	head := &atomic.Int64{}
	head.Store(100)
	node := newStateNode(t, evmSepoliaChainID, head)
	chain, err := provisionEVMChain(t, db, node.url, nil)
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
	return task, walletID, node
}

const tronHistoryTestAddress = "TQ5NMqJjW8yqvLGCzHqFKZfPjmvSbfLDCF"

func composedTronHistory(
	t *testing.T, db *gorm.DB,
) (func(context.Context) error, uuid.UUID) {
	t.Helper()
	task, walletID, _ := composedTronHistoryClaiming(t, db)
	return task, walletID
}

func composedTronHistoryClaiming(
	t *testing.T, db *gorm.DB,
) (func(context.Context) error, uuid.UUID, *atomic.Int64) {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
	claimedTotal := &atomic.Int64{}
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/block" {
			// Tronscan's tip, past any boundary: an imported wallet has no floor and reads it first.
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"number": 1 << 40}}})
			return
		}
		// Tronscan omits total unless asked; total 0 with no rows is the honest empty answer.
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

func TestAnImportedSolanaWalletIsRefusedWithoutARetentionAttestation(t *testing.T) {
	t.Parallel()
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

// The guard keys on the CAIP-2 reference, not the process mode.
func TestSolanaHistoryRetentionAttestationIsRefusedOnMainnet(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	// New refuses before reading the node, so a closed port suffices.
	compose := func(attested bool) error {
		_, err := solanaruntime.New(db, solana_client.NewRPC("http://127.0.0.1:1", 50),
			solanaruntime.Network{
				BlockchainID: uuid.New(), Reference: solanaruntime.MainnetReference,
			}, solanaruntime.Config{
				Owner:                 "solana-mainnet-attestation-test",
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

	if err := compose(false); err != nil {
		t.Fatalf("mainnet Solana refused to compose with the attestation unset: %v", err)
	}
}
