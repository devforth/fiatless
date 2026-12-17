package runtime_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	assetidentity "github.com/devforth/fiatless/application/backend/internal/assets"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	tronassets "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtimeassets"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// An in-process listing adopts revision 2 before the live scanner reloads its decoder. A history job frozen at 2
// meanwhile must wait for the lane rebuilt on the new decoder, never be read by the old one, which knows no token.
func TestAHistoryJobFrozenAtAListingWaitsForTheScannerToAdoptIt(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := &fakeNode{head: 1, blocks: nileChain(t), infos: map[int64][]*core.TransactionInfo{0: {}, 1: {}}}
	config := testConfig("tron-history-revision-test")
	config.History = historybackfill.DefaultConfig()
	config.History.RetryBaseDelay, config.History.RetryMaximumDelay = time.Millisecond, time.Millisecond
	bundle, err := tronruntime.New(db, node, tronruntime.Network{
		BlockchainID: blockchainID, Reference: tronruntime.NileReference, HistoryDiscovery: emptyDiscovery{},
	}, config)
	if err != nil {
		t.Fatalf("compose Tron runtime: %v", err)
	}
	ctx := context.Background()
	if err := bundle.Provision(ctx); err != nil {
		t.Fatalf("provision Tron runtime: %v", err)
	}
	walletID := seedActiveTronWallet(t, db, blockchainID)
	seedTronHistoryCheckpoint(t, db, blockchainID)

	var coinID uuid.UUID
	if err := db.Raw(`SELECT chain.native_coin_id FROM chains AS chain
		JOIN blockchains AS blockchain ON blockchain.chain_id = chain.id WHERE blockchain.id = ?`,
		blockchainID).Row().Scan(&coinID); err != nil {
		t.Fatal(err)
	}
	token, err := assetidentity.NewTronTRC20(tronContractAddress(t, 0xaa))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provisioning.AdmitCanonicalAsset(ctx, db, provisioning.AdmitAsset{
		BlockchainID: blockchainID, Asset: token, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: 6, CoinID: coinID, Owner: "tron-history-revision-test",
	}, tronassets.Binding()); err != nil {
		t.Fatalf("admit and adopt a TRC-20: %v", err)
	}

	type jobRow struct {
		Status       string
		AttemptCount int
		Revision     int64 `gorm:"column:allowlist_revision"`
		LastError    *string
	}
	readJob := func() jobRow {
		t.Helper()
		var job jobRow
		if err := db.Raw(`SELECT status, attempt_count, allowlist_revision, last_error FROM history_backfill_jobs
			WHERE deposit_wallet_id = ?`, walletID).Scan(&job).Error; err != nil {
			t.Fatal(err)
		}
		return job
	}
	history := bundle.HistoryTask()
	if err := history.Do(ctx); err != nil {
		t.Fatalf("history cycle before the scanner's tick: %v", err)
	}
	if job := readJob(); job.Revision != 2 || job.Status != "pending" || job.AttemptCount != 0 || job.LastError == nil ||
		!strings.Contains(*job.LastError, "history_tron_decoder_behind_revision") {
		t.Fatalf("a revision-2 job read by the revision-1 lane is %+v, want a retry that spent nothing and names "+
			"history_tron_decoder_behind_revision", job)
	}

	// The live scanner's next tick adopts revision 2 and rebuilds the history lane on its decoder.
	_ = bundle.Tasks()[0].Do(ctx)
	status := func() models.DepositHistorySyncStatus {
		t.Helper()
		var deposit models.DepositWallet
		if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
			t.Fatal(err)
		}
		return deposit.HistorySyncStatus
	}
	for deadline := time.Now().Add(10 * time.Second); status() != models.DepositHistorySyncStatusCompleted; {
		if err := bundle.HistoryTask().Do(ctx); err != nil {
			t.Fatalf("history cycle after the adoption: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the adoption the wallet is %q and its job %+v, want completed", status(), readJob())
		}
		time.Sleep(2 * time.Millisecond)
	}
}
