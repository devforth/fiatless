package tron

// History race regressions found by the TLA+ model: a history page
// writes only blocks the live scanner holds canonical (canonical_page_writer.go fenceOnTheLiveChain).

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const raceDepositTx = "d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1"

// Blocks 0 and 1 are shared by every fork; above that each fork has its own hashes.
func raceHash(fork string, position uint64) string {
	if position <= 1 {
		return strings.Repeat(fmt.Sprintf("c%d", position), 32)
	}
	return strings.Repeat(fmt.Sprintf("%s%d", strings.ToLower(fork), position), 32)
}

// Forks A, B and C on one node; C branches off B after block 2. deposit[fork][position] carries 5 TRX to the wallet.
type raceForkNode struct {
	mu      sync.Mutex
	fork    string
	tip     uint64
	deposit map[string]map[uint64]bool
	fee     map[string]map[uint64]string
	at      time.Time
	// The scanner's reads lack every deposit, as Tron's cheap reads lack TRX a contract sent.
	blind bool
	// Runs once, before the next header read: the reorg's ancestor walk.
	beforeHeader func()
}

func newRaceForkNode() *raceForkNode {
	return &raceForkNode{
		fork: "A", tip: 1,
		deposit: map[string]map[uint64]bool{"A": {2: true}, "B": {}, "C": {}},
		fee:     map[string]map[uint64]string{"A": {}, "B": {}, "C": {}},
		at:      time.Now().UTC().Add(-time.Hour).Truncate(time.Second),
	}
}

func (n *raceForkNode) switchTo(fork string, tip uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.fork, n.tip = fork, tip
}

func raceOwner(fork string, position uint64) string {
	if fork == "C" && position <= 2 {
		return "B"
	}
	return fork
}

func (n *raceForkNode) envelope(fork string, position uint64) scan.BlockEnvelope[chaintron.Observation] {
	fork = raceOwner(fork, position)
	hash := raceHash(fork, position)
	parent := strings.Repeat("00", 32)
	if position > 0 {
		parent = raceHash(raceOwner(fork, position-1), position-1)
	}
	envelope := scan.BlockEnvelope[chaintron.Observation]{
		Position: position, Hash: hash, ParentHash: parent,
		BlockTime: n.at.Add(time.Duration(position) * 3 * time.Second),
	}
	if n.deposit[fork][position] {
		recipient := walletAddress
		fee := n.fee[fork][position]
		if fee == "" {
			fee = "1000"
		}
		envelope.Observations = []chaintron.Observation{{
			TxHash: raceDepositTx, BlockHash: hash, BlockNumber: position,
			ContractType: "TransferContract", From: thirdAddress, To: &recipient,
			ValueSun: "5000000", FeeSun: fee, Succeeded: true,
		}}
	}
	return envelope
}

func (n *raceForkNode) Heads(context.Context) (scan.Heads, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return scan.Heads{Observed: scan.Head{Position: n.tip, Hash: raceHash(n.fork, n.tip)}, ObservedAt: time.Now().UTC()}, nil
}

func (n *raceForkNode) Header(_ context.Context, position uint64) (scan.BlockHeader, error) {
	n.mu.Lock()
	hook := n.beforeHeader
	n.beforeHeader = nil
	n.mu.Unlock()
	if hook != nil {
		hook()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if position > n.tip {
		return scan.BlockHeader{}, fmt.Errorf("no block %d yet", position)
	}
	return n.envelope(n.fork, position).Header(), nil
}

func (n *raceForkNode) Block(_ context.Context, position uint64) (scan.BlockEnvelope[chaintron.Observation], error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if position > n.tip {
		return scan.BlockEnvelope[chaintron.Observation]{}, fmt.Errorf("no block %d yet", position)
	}
	envelope := n.envelope(n.fork, position)
	if n.blind {
		envelope.Observations = nil
	}
	return envelope, nil
}

// The position of the node's current block carrying the deposit, or 0.
func (n *raceForkNode) depositAt() uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	for position := uint64(1); position <= n.tip; position++ {
		if len(n.envelope(n.fork, position).Observations) > 0 {
			return position
		}
	}
	return 0
}

// The history read of the same node; afterRead runs once, between the adapter's node read and CommitPage.
type raceHistoryView struct {
	node      *raceForkNode
	once      sync.Once
	afterRead func()
	reads     []uint64
	// Non-empty: reads are answered from this fork (a pool backend on a short-lived fork).
	fork string
}

func (v *raceHistoryView) Block(ctx context.Context, position uint64) (scan.BlockEnvelope[chaintron.Observation], error) {
	var envelope scan.BlockEnvelope[chaintron.Observation]
	var err error
	if v.fork != "" {
		v.node.mu.Lock()
		envelope = v.node.envelope(v.fork, position)
		v.node.mu.Unlock()
	} else {
		envelope, err = v.node.Block(ctx, position)
	}
	v.reads = append(v.reads, position)
	if v.afterRead != nil {
		v.once.Do(v.afterRead)
	}
	return envelope, err
}

type raceLane struct {
	db, runtime *gorm.DB
	networkID   uuid.UUID
	assetID     uuid.UUID
	walletID    uuid.UUID
	node        *raceForkNode
	scanner     *scan.Scanner[chaintron.Observation]
	processor   *confirmationworker.Processor
}

func seedRaceTronNetwork(t *testing.T, db *gorm.DB, confirmations int64) (networkID, assetID uuid.UUID) {
	t.Helper()
	now := time.Now().UTC().Add(-time.Second)
	coinID, chainID := uuid.New(), uuid.New()
	networkID, assetID = uuid.New(), uuid.New()
	mustSeed(t, db, &models.Coin{
		ID: coinID, Code: "trx-race-" + uuid.NewString(), Name: "Race TRX",
		Symbol: "TRX", CreatedAt: now, UpdatedAt: now,
	})
	mustSeed(t, db, &models.Chain{
		ID: chainID, Code: "tron-race-" + uuid.NewString(), Name: "Tron",
		Symbol: "TRX", NativeCoinID: &coinID, IsActive: true, CreatedAt: now, UpdatedAt: now,
	})
	mustSeed(t, db, &models.Blockchain{
		ID: networkID, ChainID: chainID, Name: "Tron Nile", Symbol: "TRX",
		Network: models.BlockchainNetwork(models.TronTestnetNile), CreatedAt: now,
	})
	mustSeed(t, db, &models.AssetAllowlistRevision{
		BlockchainID: networkID, Revision: 1,
		Manifest:    datatypes.JSON([]byte(`[{"asset_id":"` + assetID.String() + `"}]`)),
		ContentHash: "sha256:tron-race-" + networkID.String(),
		CreatedBy:   "history-race-test", ActivatedAt: now, CreatedAt: now,
	})
	decimals := 6
	mustSeed(t, db, &models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: networkID, AssetKey: "native",
		Standard: models.AssetStandardNative, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
		RegisteredRevision: 1, CreatedAt: now,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		VerifiedPosition: new(int64(1)), Verification: datatypes.JSON([]byte(`{"test":true}`)),
	})
	policyID := uuid.New()
	mustSeed(t, db, &models.ConfirmationPolicy{
		ID: policyID, BlockchainID: networkID, Version: 1,
		RequiredConfirmationCount: &confirmations,
		CreatedBy:                 "history-race-test", ChangeReason: "history race fixture", ActivatedAt: now, CreatedAt: now,
	})
	mustSeed(t, db, &models.ConfirmationPolicyHead{
		BlockchainID: networkID, PolicyID: policyID, PolicyVersion: 1,
		CreatedAt: now,
	})
	testutil.MustExec(t, db, `
		INSERT INTO chain_runtime_identities (blockchain_id, namespace, reference, activated_at, created_by, change_reason)
		VALUES (?, 'tron', 'nile', clock_timestamp(), 'history-race-test', 'runtime identity')`,
		networkID)
	return networkID, assetID
}

func newRaceLane(t *testing.T, confirmations int64) *raceLane {
	t.Helper()
	node := newRaceForkNode()
	lane := newRaceLaneOn(t, confirmations, node)
	lane.node = node
	return lane
}

// The scanner, the history lane and the confirmation worker log in as fiatless_runtime, as in production.
func newRaceLaneOn(
	t *testing.T, confirmations int64, source scan.EnvelopeSource[chaintron.Observation],
) *raceLane {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedRaceTronNetwork(t, db, confirmations)
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, db, testutil.PostgresRuntimeRole)),
		&gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := runtime.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })

	decoder, err := chaintron.NewDecoder(chaintron.Asset{ChainAssetID: assetID, Decimals: 6}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(runtime, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		t.Fatal(err)
	}
	processor, err := confirmationworker.NewProcessor(runtime, "history-race-confirmations")
	if err != nil {
		t.Fatal(err)
	}
	scanner, err := scan.NewScanner(runtime, scan.Envelopes(source), decoder, writer, scan.Config{
		Stream: chaintron.Stream, BlockchainID: networkID, AllowlistRevision: 1,
		Owner: "history-race-scanner", Provider: "tron-node", LeaseDuration: time.Minute,
		MaxReorgDepth: 5, ReorgProjector: processor, AddressMode: canonical.AddressExact,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Provision(context.Background()); err != nil {
		t.Fatalf("provision the live scanner at block 1: %v", err)
	}
	return &raceLane{db: db, runtime: runtime, networkID: networkID, assetID: assetID,
		scanner: scanner, processor: processor}
}

func (l *raceLane) next(t *testing.T) int64 {
	t.Helper()
	var position int64
	if err := l.db.Raw(`SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?`,
		l.networkID, chaintron.Stream).Row().Scan(&position); err != nil {
		t.Fatal(err)
	}
	return position
}

// Steps the scanner to next; any failed step, a halt included, fails the test.
func (l *raceLane) scanTo(t *testing.T, next int64) []scan.Outcome {
	t.Helper()
	var outcomes []scan.Outcome
	for step := range 20 {
		if l.next(t) == next {
			return outcomes
		}
		result, err := l.scanner.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("live scanner step %d (outcomes so far %v): %v", step, outcomes, err)
		}
		outcomes = append(outcomes, result.Outcome)
	}
	t.Fatalf("the live scanner never reached next_position %d: %v", next, outcomes)
	return nil
}

// A reused address: its wallets row is derived only now, so the scanner did not track the earlier blocks.
func (l *raceLane) createAndEnroll(t *testing.T) {
	t.Helper()
	l.walletID = seedTronWallet(t, l.db, l.networkID)
	l.enroll(t)
}

func (l *raceLane) enroll(t *testing.T) {
	t.Helper()
	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(EnrollmentPlan(l.networkID, time.Minute, 5))
	if err != nil {
		t.Fatal(err)
	}
	testutil.SetCreationFloor(t, l.runtime, l.walletID)
	if enrolled, err := enqueuer.EnqueueExistingWallets(context.Background(), l.runtime, []uuid.UUID{l.networkID}, 1); err != nil || enrolled.Processed != 1 {
		t.Fatalf("enroll the deposit wallet's history: %+v, %v", enrolled, err)
	}
}

// Tronscan names block 2 for the address; a refused page is retried after a millisecond, not minutes.
func (l *raceLane) historyWorker(t *testing.T, blocks BlockSource) *historybackfill.Worker {
	t.Helper()
	loader, err := NewSQLAssetLoader(l.runtime)
	if err != nil {
		t.Fatal(err)
	}
	config := historybackfill.DefaultConfig()
	config.RetryBaseDelay, config.RetryMaximumDelay = time.Millisecond, time.Millisecond
	return newTronWorker(t, l.runtime, l.networkID, l.assetID, &stubDiscovery{trx: map[int][]int64{0: {2}}},
		blocks, loader, config)
}

// One history cycle; a scheduled retry is an outcome here, not a failure.
func (l *raceLane) historyCycle(t *testing.T, worker *historybackfill.Worker) {
	t.Helper()
	if _, err := worker.RunOnce(context.Background()); err != nil && !strings.Contains(err.Error(), "retry scheduled") {
		t.Fatalf("history cycle: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
}

func (l *raceLane) runHistory(t *testing.T, worker *historybackfill.Worker) {
	t.Helper()
	for cycle := 0; cycle < 8 && l.historyStatus(t) != "completed"; cycle++ {
		l.historyCycle(t, worker)
	}
	if status := l.historyStatus(t); status != "completed" {
		t.Fatalf("history is %q after 8 cycles; want completed", status)
	}
}

func (l *raceLane) historyStatus(t *testing.T) string {
	t.Helper()
	var status string
	if err := l.db.Raw(`SELECT history_sync_status FROM deposit_wallets WHERE id = ?`, l.walletID).
		Row().Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// Deliveries refused since the job's last committed page because a block they read is not the scanner's, while it
// waits to read them again; each spent no attempt.
func (l *raceLane) refusals(t *testing.T) int64 {
	t.Helper()
	var refused, spent int64
	if err := l.db.Raw(`
		SELECT COALESCE(max(delivery_count) FILTER (WHERE status = 'pending'
		           AND last_error LIKE '%history_block_not_canonical%'), 0),
		       COALESCE(max(attempt_count), 0)
		  FROM history_backfill_jobs WHERE deposit_wallet_id = ?`,
		l.walletID).Row().Scan(&refused, &spent); err != nil {
		t.Fatal(err)
	}
	if spent != 0 {
		t.Fatalf("a refused page spent %d attempt(s); it clears by itself and must spend none", spent)
	}
	return refused
}

func (l *raceLane) drain(t *testing.T) {
	t.Helper()
	if _, err := confirmationworker.Drain(context.Background(), l.processor, l.networkID, chaintron.Stream, 64); err != nil {
		t.Fatalf("drain the confirmations: %v", err)
	}
}

type raceLedger struct {
	TxState     string
	TxBlockHash string
	Net         string
	Announced   int64
	Confirmed   string
}

func (l *raceLane) ledger(t *testing.T) raceLedger {
	t.Helper()
	var out raceLedger
	if err := l.db.Raw(`
		SELECT COALESCE((SELECT state FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?), 'absent'),
		       COALESCE((SELECT inclusion_block_hash FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?), ''),
		       trim_scale(COALESCE((SELECT sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END)
		                              FROM ledger_postings WHERE chain_asset_id = ?), 0))::text,
		       (SELECT count(*) FROM outbox_events WHERE aggregate_type = 'chain_transaction'
		           AND event_type = 'transaction.confirmed'
		           AND aggregate_id = (SELECT id::text FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?)),
		       trim_scale(COALESCE((SELECT confirmed_amount FROM wallet_asset_balances
		                             WHERE wallet_id = ? AND chain_asset_id = ?), 0))::text`,
		l.networkID, raceDepositTx, l.networkID, raceDepositTx, l.assetID, l.networkID, raceDepositTx,
		l.walletID, l.assetID).Row().Scan(&out.TxState, &out.TxBlockHash, &out.Net, &out.Announced, &out.Confirmed); err != nil {
		t.Fatal(err)
	}
	return out
}

// A page read before a 2-block reorg (fork B drops the deposit) and committed after the rewind used to credit
// 5 TRX at the orphaned block under a 3-confirmation policy, and announce it. Now it is refused and read again.
func TestAHistoryPageReadBeforeARewindCreditsNothingNoCanonicalBlockCarries(t *testing.T) {
	for _, race := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed after the rewind %v", race), func(t *testing.T) {
			lane := newRaceLane(t, 3)
			lane.node.switchTo("A", 3)
			lane.scanTo(t, 4)
			lane.createAndEnroll(t)
			reorg := func() {
				lane.node.switchTo("B", 5)
				if outcomes := lane.scanTo(t, 6); len(outcomes) == 0 || outcomes[0] != scan.OutcomeRewound {
					t.Fatalf("premise: the scanner did not rewind fork A first: %v", outcomes)
				}
			}
			view := &raceHistoryView{node: lane.node}
			if race {
				view.afterRead = reorg
			}
			worker := lane.historyWorker(t, view)
			lane.historyCycle(t, worker)
			if refused := lane.refusals(t); race != (refused > 0) {
				t.Fatalf("pages refused %d time(s); want a refusal only when the page commits after the rewind", refused)
			}
			lane.runHistory(t, worker)
			if !race {
				reorg()
			}
			if len(view.reads) == 0 || view.reads[0] != 2 {
				t.Fatalf("premise: history never read block 2 (reads %v)", view.reads)
			}
			lane.drain(t)
			lane.scanTo(t, 6)
			lane.drain(t)
			got := lane.ledger(t)
			if lane.node.depositAt() != 0 {
				t.Fatal("premise: fork B must not carry the deposit")
			}
			if got.Net != "0" || got.Announced != 0 || got.Confirmed != "0" || got.TxState == "confirmed" {
				t.Errorf("a deposit no canonical block carries is credited %s TRX (tx %s at %q), announced %d time(s), "+
					"%s TRX confirmed", got.Net, got.TxState, got.TxBlockHash, got.Announced, got.Confirmed)
			}
		})
	}
}

// Fork B re-includes the deposit in block 3. At another fee the scanner used to halt for good (and
// again after Clear halt); at the same fee the stale inclusion survived the later reorg that removed the deposit.
func TestADepositReincludedDuringAHistoryPageIsFollowedByTheScanner(t *testing.T) {
	for _, test := range []struct {
		name string
		feeB string
		race bool
	}{
		{"another fee, page before the reorg", "2000", false},
		{"another fee, page after the rewind", "2000", true},
		{"the same fee, page before the reorg", "1000", false},
		{"the same fee, page after the rewind", "1000", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			lane := newRaceLane(t, 3)
			lane.node.deposit["B"][3] = true
			lane.node.fee["B"][3] = test.feeB
			lane.node.switchTo("A", 3)
			lane.scanTo(t, 4)
			lane.createAndEnroll(t)
			rewind := func() {
				lane.node.switchTo("B", 5)
				result, err := lane.scanner.RunOnce(context.Background())
				if err != nil || result.Outcome != scan.OutcomeRewound {
					t.Fatalf("premise: the scanner did not rewind fork A: %+v, %v", result, err)
				}
			}
			view := &raceHistoryView{node: lane.node}
			worker := lane.historyWorker(t, view)
			if test.race {
				view.afterRead = rewind
				lane.historyCycle(t, worker)
				if lane.refusals(t) == 0 || lane.historyStatus(t) == "completed" {
					t.Fatal("the page read before the rewind committed after it")
				}
			} else {
				lane.runHistory(t, worker)
				rewind()
			}
			// The scanner follows fork B to its tip, the deposit in block 3, without a halt.
			lane.scanTo(t, 6)
			lane.runHistory(t, worker)
			lane.drain(t)
			first := lane.ledger(t)
			if first.Net != "5" || first.TxBlockHash != raceHash("B", 3) || first.TxState != "confirmed" {
				t.Fatalf("the deposit re-included in block 3 is %s at %q with ledger net %s; want confirmed at %s, 5",
					first.TxState, first.TxBlockHash, first.Net, raceHash("B", 3))
			}
			// Fork C replaces blocks 3..5 and never carries the deposit: its credit must go.
			lane.node.switchTo("C", 6)
			lane.scanTo(t, 7)
			lane.drain(t)
			second := lane.ledger(t)
			if lane.node.depositAt() != 0 {
				t.Fatal("premise: fork C must not carry the deposit")
			}
			if second.Net != "0" || second.Confirmed != "0" || second.TxState != "reverted" {
				t.Errorf("after the reorg that removed the deposit: tx %s at %q, ledger net %s, confirmed %s",
					second.TxState, second.TxBlockHash, second.Net, second.Confirmed)
			}
		})
	}
}

// The check and the write are one step: a rewind that starts while a page commits waits on the checkpoint's KEY SHARE,
// then reverts what the page wrote instead of leaving it on the block it orphans.
func TestARewindWaitsForACommittingHistoryPageAndRevertsWhatItWrote(t *testing.T) {
	lane := newRaceLane(t, 3)
	lane.node.switchTo("A", 3)
	lane.scanTo(t, 4)
	lane.createAndEnroll(t)
	rewindWaitsForThePage(t, lane, "B")
}

// So does a page that re-includes a payment: the scanner credited it in A2, and its read of B2 lacked it.
func TestARewindWaitsForAWalkThatReincludesAPaymentAndRevertsIt(t *testing.T) {
	lane := newRaceLane(t, 1)
	lane.walletID = seedTronWallet(t, lane.db, lane.networkID)
	lane.node.switchTo("A", 3)
	lane.scanTo(t, 4)
	lane.drain(t)
	lane.node.deposit["B"][2] = true
	lane.node.blind = true
	lane.node.switchTo("B", 4)
	lane.scanTo(t, 5)
	lane.node.blind = false
	if got := lane.ledger(t); got.TxState != "reverted" || got.Announced != 1 {
		t.Fatalf("premise: the reorg left %+v, want the deposit confirmed once, then reverted", got)
	}
	lane.enroll(t)
	rewindWaitsForThePage(t, lane, "A")
}

// Holds a page of the node's fork uncommitted while the scanner adds a block, which waits for no page, then meets
// fork to.
func rewindWaitsForThePage(t *testing.T, lane *raceLane, to string) {
	t.Helper()
	from, tip := lane.node.fork, lane.node.tip
	ctx := context.Background()
	decoder, err := chaintron.NewDecoder(chaintron.Asset{ChainAssetID: lane.assetID, Decimals: 6}, nil)
	if err != nil {
		t.Fatal(err)
	}
	loader, err := NewSQLAssetLoader(lane.runtime)
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := NewAdapter(lane.networkID, &stubDiscovery{trx: map[int][]int64{0: {2}}}, lane.node, decoder, 1,
		loader, Config{})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(lane.runtime, canonical.WithAddressMode(lane.networkID, canonical.AddressExact))
	if err != nil {
		t.Fatal(err)
	}
	pages, err := historybackfill.NewCanonicalPageWriter(writer)
	if err != nil {
		t.Fatal(err)
	}
	store, err := historybackfill.NewSQLStore(lane.runtime, pages)
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.Claim(ctx, "history-race-lock", []historybackfill.AdapterKey{adapter.Key()}, time.Minute)
	if err != nil {
		t.Fatalf("claim the history job: %v", err)
	}
	page, err := adapter.FetchPage(ctx, *job)
	if err != nil {
		t.Fatalf("read fork %s's block 2: %v", from, err)
	}

	tx := lane.runtime.Begin()
	t.Cleanup(func() { tx.Rollback() })
	if err := pages.WriteHistoryPage(ctx, tx, *job, page); err != nil {
		t.Fatalf("write the page while fork %s is canonical: %v", from, err)
	}
	lane.node.switchTo(from, tip+1)
	unblocked, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if result, err := lane.scanner.RunOnce(unblocked); err != nil || result.Outcome != scan.OutcomeBlock {
		t.Fatalf("the scanner's next block beside the page: %+v, %v", result, err)
	}
	lane.node.switchTo(to, tip+2)
	done := make(chan error, 1)
	go func() {
		_, err := lane.scanner.RunOnce(ctx)
		done <- err
	}()
	var scanned error
	finished, waited := false, false
	for deadline := time.Now().Add(10 * time.Second); !finished && !waited && time.Now().Before(deadline); {
		select {
		case scanned = <-done:
			finished = true
		default:
			var blocked int64
			if err := lane.db.Raw(`SELECT count(*) FROM pg_locks AS lock JOIN pg_stat_activity AS session
				ON session.pid = lock.pid WHERE NOT lock.granted AND session.datname = current_database()`).Row().Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			waited = blocked > 0
			time.Sleep(10 * time.Millisecond)
		}
	}
	t.Logf("the rewind was waiting on the page when it committed: %v (finished first: %v)", waited, finished)
	if err := tx.Commit().Error; err != nil {
		t.Fatalf("commit the page: %v", err)
	}
	if !finished {
		scanned = <-done
	}
	if scanned != nil {
		t.Fatalf("the scanner's rewind of fork %s: %v", from, scanned)
	}
	if got := lane.ledger(t); got.TxState != "reverted" || got.Net != "0" {
		t.Fatalf("the page's deposit is %s at %q, ledger net %s, after the rewind of its block (the rewind waited for the "+
			"page: %v)", got.TxState, got.TxBlockHash, got.Net, waited)
	}
}

// The scanner still held fork B's block 2 when history wrote the deposit at fork A's block 2 and the worker
// confirmed it by position; re-ingesting A2 then re-anchored its events at provisional finality, so the confirmed
// balance read 0 against 5 in the ledger, for good. Now the page waits until the scanner holds A2 itself.
func TestAHistoryPageAheadOfTheScannersForkNeverDemotesAConfirmedDeposit(t *testing.T) {
	lane := newRaceLane(t, 2)
	lane.node.switchTo("B", 3)
	lane.scanTo(t, 4)
	lane.createAndEnroll(t)
	lane.node.switchTo("A", 5)
	worker := lane.historyWorker(t, &raceHistoryView{node: lane.node})
	lane.historyCycle(t, worker)
	lane.drain(t)
	lane.scanTo(t, 6)
	lane.runHistory(t, worker)
	lane.drain(t)
	if got := lane.ledger(t); got.TxState != "confirmed" || got.Net != "5" || got.Confirmed != "5" {
		t.Errorf("the deposit in block 2 is %s with ledger net %s and confirmed balance %s; want confirmed, 5 and 5",
			got.TxState, got.Net, got.Confirmed)
	}
}

// The read of block 2 is answered from a short-lived fork that lacks the deposit. The walk used to complete
// without it; now the page waits until its read agrees with the scanner, then imports the deposit.
func TestAHistoryReadOfAForkBlockWaitsAndThenImportsTheDeposit(t *testing.T) {
	for _, fork := range []string{"A", "B"} {
		t.Run("history read from fork "+fork, func(t *testing.T) {
			lane := newRaceLane(t, 3)
			lane.node.switchTo("A", 5)
			lane.scanTo(t, 6)
			lane.createAndEnroll(t)
			view := &raceHistoryView{node: lane.node, fork: fork}
			worker := lane.historyWorker(t, view)
			if fork != "A" {
				lane.historyCycle(t, worker)
				lane.historyCycle(t, worker)
				if lane.refusals(t) < 2 || lane.historyStatus(t) == "completed" {
					t.Fatalf("a read of fork B's block 2 was accepted while the scanner holds fork A (history %s)",
						lane.historyStatus(t))
				}
				view.fork = "" // the backend caught up
			}
			lane.runHistory(t, worker)
			lane.drain(t)
			got := lane.ledger(t)
			if lane.node.depositAt() != 2 {
				t.Fatal("premise: fork A carries the deposit in block 2")
			}
			if got.Net != "5" || got.TxState != "confirmed" || got.Announced != 1 {
				t.Errorf("the 5 TRX deposit in canonical block 2 is %s with ledger net %s, announced %d time(s)",
					got.TxState, got.Net, got.Announced)
			}
		})
	}
}
