package runtime_test

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/solana/solanatest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// One finalized chain behind one URL, answering as Agave does: a backend whose block store starts at
// prunedFirst lists getBlocks from max(start, prunedFirst) and answers getBlock below it with -32001.
type agavePool struct {
	mu          sync.Mutex
	slot        uint64
	genesis     solanago.Hash
	blocks      map[uint64]*solanarpc.GetBlockResult
	prunedFirst uint64
	// Which calls reach that backend, by method and slot (getBlocks: its start slot).
	toPruned func(method string, slot uint64) bool
}

// From a healthy backend: the pruned one's refusals are getBlock's and getBlocks'.
func (p *agavePool) GetLatestBlockhash(
	ctx context.Context, _ solanarpc.CommitmentType,
) (*solanarpc.GetLatestBlockhashResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return solanatest.LatestBlockhash(ctx, p.slot,
		func(_ context.Context, slot uint64, _ *solanarpc.GetBlockOpts) (*solanarpc.GetBlockResult, error) {
			return p.blocks[slot], nil
		})
}

func (p *agavePool) GetGenesisHash(context.Context) (solanago.Hash, error) {
	return p.genesis, nil
}

func (p *agavePool) GetBlocks(
	_ context.Context, start uint64, end *uint64, _ solanarpc.CommitmentType,
) (solanarpc.BlocksResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	from := start
	if p.toPruned != nil && p.toPruned("getBlocks", start) && p.prunedFirst > from {
		from = p.prunedFirst
	}
	last := p.slot
	if end != nil && *end < last {
		last = *end
	}
	slots := solanarpc.BlocksResult{}
	for slot := range p.blocks {
		if slot >= from && slot <= last {
			slots = append(slots, slot)
		}
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i] < slots[j] })
	return slots, nil
}

func (p *agavePool) RPCCallWithCallback(
	ctx context.Context, method string, params []any, callback func(*http.Request, *http.Response) error,
) error {
	return solanatest.Serve(ctx, method, params, callback, p.GetBlockWithOpts)
}

func (p *agavePool) GetBlockWithOpts(
	_ context.Context, slot uint64, _ *solanarpc.GetBlockOpts,
) (*solanarpc.GetBlockResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.toPruned != nil && p.toPruned("getBlock", slot) && slot < p.prunedFirst {
		return nil, &jsonrpc.RPCError{Code: -32001, Message: fmt.Sprintf(
			"Block %d cleaned up, does not exist on node. First available block: %d", slot, p.prunedFirst)}
	}
	block, produced := p.blocks[slot]
	if !produced || slot > p.slot {
		return nil, solanarpc.ErrNotConfirmed
	}
	served := *block
	served.ParentSlot = 0
	for candidate := range p.blocks {
		if candidate < slot && candidate > served.ParentSlot {
			served.ParentSlot = candidate
		}
	}
	return &served, nil
}

// The first such call reaches the pruned backend; later ones a healthy one.
func onceEach(keys ...string) func(string, uint64) bool {
	pending := map[string]bool{}
	for _, key := range keys {
		pending[key] = true
	}
	return func(method string, slot uint64) bool {
		key := fmt.Sprintf("%s:%d", method, slot)
		if pending[key] {
			delete(pending, key)
			return true
		}
		return false
	}
}

func runtimeRoleDB(t *testing.T, db *gorm.DB) *gorm.DB {
	t.Helper()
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
	return runtime
}

// A customer deposit wallet asking for SOL, beside the treasury as the network's main wallet.
func seedSOLDepositWallet(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, customer, treasury string) {
	t.Helper()
	native := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	metaID, treasuryWallet, customerWallet, depositID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	testutil.SeedCustodyRoot(t, db, metaID, blockchainID, treasury)
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		  VALUES (?, ?, ?, 0, 'm/44''/501''/0''/0''', now(), now())`, []any{treasuryWallet, treasury, metaID}},
		{`INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		  VALUES (?, ?, ?, 1, 'm/44''/501''/1''/0''', now(), now())`, []any{customerWallet, customer, metaID}},
		{`INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type,
			address, status, requested_by
		  ) VALUES (?, ?, ?, 'skip-proof-customer', 'solana_base58', ?, 'active', 'test')`,
			[]any{depositID, blockchainID, customerWallet, customer}},
		{`INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id)
		  VALUES (?, ?, ?)`, []any{depositID, blockchainID, native}},
	} {
		if err := db.Exec(statement.sql, statement.args...).Error; err != nil {
			t.Fatalf("seed the deposit wallet: %v", err)
		}
	}
}

type depositView struct {
	State     string `gorm:"column:state"`
	Credited  string `gorm:"column:credited"`
	Reversals int64  `gorm:"column:reversals"`
	Reverted  int64  `gorm:"column:reverted_events"`
	Confirmed int64  `gorm:"column:confirmed_events"`
}

// What the merchant sees for one deposit; a reversal posting links by reverses_posting_id, not by effect.
func readDeposit(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, txHash string) depositView {
	t.Helper()
	var view depositView
	if err := db.Raw(`
		WITH RECURSIVE posting_chain AS (
			SELECT posting.id, posting.direction, posting.amount, posting.reverses_posting_id, event.chain_transaction_id
			  FROM ledger_postings posting
			  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
			  JOIN chain_events event ON event.id = effect.event_id
			 WHERE posting.source_type = 'chain_effect'
			UNION ALL
			SELECT next.id, next.direction, next.amount, next.reverses_posting_id, posting_chain.chain_transaction_id
			  FROM ledger_postings next
			  JOIN posting_chain ON next.reverses_posting_id = posting_chain.id
		)
		SELECT ct.state,
		       trim_scale(COALESCE((SELECT SUM(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END)
		                   FROM posting_chain posting WHERE posting.chain_transaction_id = ct.id), 0))::text AS credited,
		       (SELECT count(*) FROM posting_chain posting
		         WHERE posting.chain_transaction_id = ct.id AND posting.reverses_posting_id IS NOT NULL) AS reversals,
		       (SELECT count(*) FROM outbox_events o
		         WHERE o.aggregate_id = ct.id::text AND o.event_type = 'transaction.reverted') AS reverted_events,
		       (SELECT count(*) FROM outbox_events o
		         WHERE o.aggregate_id = ct.id::text AND o.event_type = 'transaction.confirmed') AS confirmed_events
		  FROM chain_transactions ct
		 WHERE ct.blockchain_id = ? AND ct.tx_hash = ?`, blockchainID, txHash).Scan(&view).Error; err != nil {
		t.Fatal(err)
	}
	return view
}

type checkpointView struct {
	Next      int64   `gorm:"column:next_position"`
	LastBlock int64   `gorm:"column:last_block_position"`
	Halted    bool    `gorm:"column:halted"`
	LastError *string `gorm:"column:last_error"`
}

func readCheckpoint(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) checkpointView {
	t.Helper()
	var view checkpointView
	if err := db.Raw(`
		SELECT checkpoint.next_position, block.position AS last_block_position,
		       checkpoint.halted_at IS NOT NULL AS halted, checkpoint.last_error
		  FROM chain_sync_checkpoints AS checkpoint
		  JOIN chain_blocks AS block ON block.id = checkpoint.last_block_id
		 WHERE checkpoint.blockchain_id = ? AND checkpoint.stream = ?`,
		blockchainID, chainsolana.Stream).Scan(&view).Error; err != nil {
		t.Fatal(err)
	}
	return view
}

func (c checkpointView) waitingNamed() bool {
	return !c.Halted && c.LastError != nil && *c.LastError == chainsolana.NodeHistoryUnavailable
}

func orphanedBlocks(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) int64 {
	t.Helper()
	var orphaned int64
	if err := db.Raw(`SELECT count(*) FROM chain_blocks WHERE blockchain_id = ? AND status = 'orphaned'`,
		blockchainID).Row().Scan(&orphaned); err != nil {
		t.Fatal(err)
	}
	return orphaned
}

// A backend restarted from a snapshot at slot 103 answers both reads of slot 102; slot 101 holds a
// finalized, confirmed 2 SOL deposit, and the chain never reorganizes.
func TestASnapshotRestartedBackendNeverReversesAFinalizedDeposit(t *testing.T) {
	for _, variant := range []struct {
		name        string
		prunedFirst uint64
	}{
		{"every backend holds slot 102", 0},
		{"the backend answering slot 102 starts at 103", 103},
	} {
		t.Run(variant.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			blockchainID := seedNetwork(t, db)
			payer, customer, treasury := solanago.NewWallet().PublicKey(), solanago.NewWallet().PublicKey(),
				solanago.NewWallet().PublicKey()
			node := &agavePool{
				slot: 100, genesis: clusterGenesis(t, solanaruntime.DevnetReference),
				blocks: map[uint64]*solanarpc.GetBlockResult{100: slotBlock(0x10, 0x0f)},
			}
			bundle, err := solanaruntime.New(runtimeRoleDB(t, db), node, solanaruntime.Network{
				BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference,
			}, testConfig("skip-proof-pool"))
			if err != nil || bundle == nil {
				t.Fatalf("compose the Solana runtime: %v", err)
			}
			if err := bundle.Provision(context.Background()); err != nil {
				t.Fatalf("provision: %v", err)
			}
			seedSOLDepositWallet(t, db, blockchainID, customer.String(), treasury.String())
			tasks := tasksByName(t, bundle, blockchainID)
			live, confirm := tasks["canonical-solana-live"], tasks["canonical-solana-confirmation"]

			deposit := signatureHash(0x77)
			node.mu.Lock()
			node.blocks[101] = slotBlock(0x11, 0x10, transfer(t, 0x77, payer, customer, 2_000_000_000, 5_000))
			node.slot = 101
			node.mu.Unlock()
			if err := live(context.Background()); err != nil {
				t.Fatalf("live task, slot 101: %v", err)
			}
			if err := confirm(context.Background()); err != nil {
				t.Fatalf("confirmation task, slot 101: %v", err)
			}
			credited := depositView{State: "confirmed", Credited: "2", Confirmed: 1}
			if got := readDeposit(t, db, blockchainID, deposit); got != credited {
				t.Fatalf("premise: the finalized deposit should be confirmed and credited 2 SOL: %+v", got)
			}

			node.mu.Lock()
			node.blocks[102] = slotBlock(0x12, 0x11)
			node.blocks[103] = slotBlock(0x13, 0x12)
			node.slot = 103
			node.prunedFirst = variant.prunedFirst
			node.toPruned = onceEach("getBlock:102", "getBlocks:102")
			node.mu.Unlock()
			if variant.prunedFirst > 0 {
				err := live(context.Background())
				if err == nil || !strings.Contains(err.Error(), chainsolana.NodeHistoryUnavailable) ||
					!strings.Contains(err.Error(), "SOLANA_NODE_URL") {
					t.Fatalf("the restarted backend's answer must stop the step by name, got %v", err)
				}
				if checkpoint := readCheckpoint(t, db, blockchainID); !checkpoint.waitingNamed() ||
					checkpoint.Next != 102 || checkpoint.LastBlock != 101 {
					t.Fatalf("slot 102 must be neither skipped nor read: %+v", checkpoint)
				}
				if got := readDeposit(t, db, blockchainID, deposit); got != credited {
					t.Fatalf("the finalized deposit moved while slot 102 was unproven: %+v", got)
				}
			}
			if err := live(context.Background()); err != nil {
				t.Fatalf("live task once a backend holding slot 102 answers: %v", err)
			}
			if err := confirm(context.Background()); err != nil {
				t.Fatalf("confirmation task, slot 103: %v", err)
			}
			if checkpoint := readCheckpoint(t, db, blockchainID); checkpoint.Next != 104 || checkpoint.LastBlock != 103 ||
				checkpoint.Halted || checkpoint.LastError != nil {
				t.Fatalf("the scanner did not read slots 102 and 103: %+v", checkpoint)
			}
			if got := readDeposit(t, db, blockchainID, deposit); got != credited {
				t.Fatalf("a finalized deposit on a chain that never reorganized was reversed: %+v", got)
			}
			if orphaned := orphanedBlocks(t, db, blockchainID); orphaned != 0 {
				t.Fatalf("%d finalized blocks were orphaned on a chain that never reorganized", orphaned)
			}
		})
	}
}

// One node whose ledger cleanup passed the scanner: its first available block is 108 while the scanner
// waits at 106. Slots 106 and 107 hold blocks, and 106 and 110 pay the customer.
func TestAPrunedNodeIsWaitedOnByNameNotSkippedAndHalted(t *testing.T) {
	for _, variant := range []struct {
		name        string
		prunedFirst uint64
	}{
		{"an archival node", 0},
		{"a node whose first available block is 108", 108},
	} {
		t.Run(variant.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			blockchainID := seedNetwork(t, db)
			payer, customer, treasury := solanago.NewWallet().PublicKey(), solanago.NewWallet().PublicKey(),
				solanago.NewWallet().PublicKey()
			node := &agavePool{
				slot: 100, genesis: clusterGenesis(t, solanaruntime.DevnetReference),
				blocks: map[uint64]*solanarpc.GetBlockResult{100: slotBlock(0x10, 0x0f)},
			}
			config := testConfig("skip-proof-single")
			config.MaxReorgDepth = 3
			bundle, err := solanaruntime.New(runtimeRoleDB(t, db), node, solanaruntime.Network{
				BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference,
			}, config)
			if err != nil || bundle == nil {
				t.Fatalf("compose the Solana runtime: %v", err)
			}
			if err := bundle.Provision(context.Background()); err != nil {
				t.Fatalf("provision: %v", err)
			}
			seedSOLDepositWallet(t, db, blockchainID, customer.String(), treasury.String())
			tasks := tasksByName(t, bundle, blockchainID)
			live, confirm := tasks["canonical-solana-live"], tasks["canonical-solana-confirmation"]

			node.mu.Lock()
			for slot := uint64(101); slot <= 105; slot++ {
				node.blocks[slot] = slotBlock(byte(0x10+slot-100), byte(0x10+slot-101))
			}
			node.slot = 105
			node.mu.Unlock()
			if err := live(context.Background()); err != nil {
				t.Fatalf("live task, slots 101-105: %v", err)
			}
			if checkpoint := readCheckpoint(t, db, blockchainID); checkpoint.Next != 106 {
				t.Fatalf("premise: the scanner should rest at 106: %+v", checkpoint)
			}

			early, late := signatureHash(0x86), signatureHash(0x88)
			node.mu.Lock()
			for slot := uint64(106); slot <= 112; slot++ {
				var transactions []solanarpc.TransactionWithMeta
				switch slot {
				case 106:
					transactions = append(transactions, transfer(t, 0x86, payer, customer, 1_000_000_000, 5_000))
				case 110:
					transactions = append(transactions, transfer(t, 0x88, payer, customer, 3_000_000_000, 5_000))
				}
				node.blocks[slot] = slotBlock(byte(0x10+slot-100), byte(0x10+slot-101), transactions...)
			}
			node.slot = 112
			node.prunedFirst = variant.prunedFirst
			node.toPruned = func(string, uint64) bool { return true }
			node.mu.Unlock()

			if variant.prunedFirst > 0 {
				for run := 1; run <= 2; run++ {
					err := live(context.Background())
					if err == nil || !strings.Contains(err.Error(), chainsolana.NodeHistoryUnavailable) ||
						!strings.Contains(err.Error(), "SOLANA_NODE_URL") {
						t.Fatalf("run %d: a node that lacks slot 106 must stop the step by name, got %v", run, err)
					}
					if checkpoint := readCheckpoint(t, db, blockchainID); !checkpoint.waitingNamed() ||
						checkpoint.Next != 106 || checkpoint.LastBlock != 105 {
						t.Fatalf("run %d: slots the node no longer holds were skipped or halted on: %+v", run, checkpoint)
					}
				}
				// The runbook's step: point the network at a node that keeps the slots.
				node.mu.Lock()
				node.prunedFirst = 0
				node.mu.Unlock()
			}
			if err := live(context.Background()); err != nil {
				t.Fatalf("live task on a node that holds every slot: %v", err)
			}
			if err := confirm(context.Background()); err != nil {
				t.Fatalf("confirmation task: %v", err)
			}
			if checkpoint := readCheckpoint(t, db, blockchainID); checkpoint.Next != 113 || checkpoint.Halted ||
				checkpoint.LastError != nil {
				t.Fatalf("the scanner did not read slots 106 to 112: %+v", checkpoint)
			}
			for hash, amount := range map[string]string{early: "1", late: "3"} {
				want := depositView{State: "confirmed", Credited: amount, Confirmed: 1}
				if got := readDeposit(t, db, blockchainID, hash); got != want {
					t.Fatalf("deposit %s = %+v, want %+v", hash, got, want)
				}
			}
			if orphaned := orphanedBlocks(t, db, blockchainID); orphaned != 0 {
				t.Fatalf("%d blocks were orphaned on a chain that never reorganized", orphaned)
			}
		})
	}
}

// The checkpoint passed slots 106 and 107, which hold blocks, as empty, as a node that answered them skipped leaves
// it: it rests at 108 with block 105 last. The walk from 108's parent reads the block stored before 105, so the runbook's door is a
// node that holds 104; on one that starts at 105 the walk waits on the node.
func TestASlotPassedAsEmptyIsRecoveredOnANodeHoldingTheBlockBeforeTheLast(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	payer, customer, treasury := solanago.NewWallet().PublicKey(), solanago.NewWallet().PublicKey(),
		solanago.NewWallet().PublicKey()
	node := &agavePool{
		slot: 100, genesis: clusterGenesis(t, solanaruntime.DevnetReference),
		blocks: map[uint64]*solanarpc.GetBlockResult{100: slotBlock(0x10, 0x0f)},
	}
	bundle, err := solanaruntime.New(runtimeRoleDB(t, db), node, solanaruntime.Network{
		BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference,
	}, testConfig("skip-proof-upgrade"))
	if err != nil || bundle == nil {
		t.Fatalf("compose the Solana runtime: %v", err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	seedSOLDepositWallet(t, db, blockchainID, customer.String(), treasury.String())
	tasks := tasksByName(t, bundle, blockchainID)
	live, confirm := tasks["canonical-solana-live"], tasks["canonical-solana-confirmation"]

	settled, missed := signatureHash(0x85), signatureHash(0x86)
	node.mu.Lock()
	for slot := uint64(101); slot <= 112; slot++ {
		var transactions []solanarpc.TransactionWithMeta
		switch slot {
		case 105:
			transactions = append(transactions, transfer(t, 0x85, payer, customer, 1_000_000_000, 5_000))
		case 106:
			transactions = append(transactions, transfer(t, 0x86, payer, customer, 2_000_000_000, 5_000))
		}
		node.blocks[slot] = slotBlock(byte(0x10+slot-100), byte(0x10+slot-101), transactions...)
	}
	node.slot = 105
	node.mu.Unlock()
	if err := live(context.Background()); err != nil {
		t.Fatalf("live task, slots 101-105: %v", err)
	}
	if err := confirm(context.Background()); err != nil {
		t.Fatalf("confirmation task, slot 105: %v", err)
	}
	credited := depositView{State: "confirmed", Credited: "1", Confirmed: 1}
	if got := readDeposit(t, db, blockchainID, settled); got != credited {
		t.Fatalf("premise: the deposit at 105 should be confirmed and credited 1 SOL: %+v", got)
	}

	// What such a node leaves: no block row for 106 or 107, and the checkpoint past them.
	testutil.MustExec(t, db, `UPDATE chain_sync_checkpoints SET next_position = 108
		WHERE blockchain_id = ? AND stream = ?`, blockchainID, chainsolana.Stream)
	node.mu.Lock()
	node.slot = 112
	node.prunedFirst = 105
	node.toPruned = func(string, uint64) bool { return true }
	node.mu.Unlock()
	err = live(context.Background())
	if err == nil || !strings.Contains(err.Error(), "read_reorg_ancestor_failed") ||
		!strings.Contains(err.Error(), "after slot 104") || !strings.Contains(err.Error(), "SOLANA_NODE_URL") {
		t.Fatalf("a walk to slot 104 on a node that starts at 105 must wait naming the node, got %v", err)
	}
	if checkpoint := readCheckpoint(t, db, blockchainID); checkpoint.Halted || checkpoint.Next != 108 ||
		checkpoint.LastBlock != 105 || checkpoint.LastError == nil || *checkpoint.LastError != "read_reorg_ancestor_failed" {
		t.Fatalf("the walk on a node that lacks slot 104 halted or moved: %+v", checkpoint)
	}
	if got := readDeposit(t, db, blockchainID, settled); got != credited {
		t.Fatalf("the deposit at 105 moved while the walk waited: %+v", got)
	}

	node.mu.Lock()
	node.prunedFirst = 104
	node.mu.Unlock()
	if err := live(context.Background()); err != nil {
		t.Fatalf("live task on a node that holds slot 104: %v", err)
	}
	if err := confirm(context.Background()); err != nil {
		t.Fatalf("confirmation task: %v", err)
	}
	if checkpoint := readCheckpoint(t, db, blockchainID); checkpoint.Next != 113 || checkpoint.Halted ||
		checkpoint.LastError != nil {
		t.Fatalf("the scanner did not rewind 105 and read on to 112: %+v", checkpoint)
	}
	// The runbook's cost: block 105's credit is taken back and given back (a reversal, then its own
	// reversal), one webhook each way.
	if got, want := readDeposit(t, db, blockchainID, settled),
		(depositView{State: "confirmed", Credited: "1", Reversals: 2, Reverted: 1, Confirmed: 2}); got != want {
		t.Fatalf("the deposit at 105 = %+v, want %+v", got, want)
	}
	if got, want := readDeposit(t, db, blockchainID, missed),
		(depositView{State: "confirmed", Credited: "2", Confirmed: 1}); got != want {
		t.Fatalf("the deposit at 106 the checkpoint passed = %+v, want %+v", got, want)
	}
}
