package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/chainsync/tron"
	"fiatless/internal/confirmationworker"
	"fiatless/pkg/chainhash"
)

// A Tron node as the canonical scanner reads it; a test mines blocks on top of its head or forks below it.
type tronChain struct {
	blocks map[uint64]scan.BlockEnvelope[tron.Observation]
	head   uint64
}

func (c *tronChain) Heads(context.Context) (scan.Heads, error) {
	head := c.blocks[c.head]
	return scan.Heads{Observed: scan.Head{Position: head.Position, Hash: head.Hash}, ObservedAt: time.Now().UTC()}, nil
}

func (c *tronChain) Header(_ context.Context, position uint64) (scan.BlockHeader, error) {
	block, ok := c.blocks[position]
	if !ok {
		return scan.BlockHeader{}, fmt.Errorf("the Tron chain has no block %d", position)
	}
	return block.Header(), nil
}

func (c *tronChain) Block(_ context.Context, position uint64) (scan.BlockEnvelope[tron.Observation], error) {
	block, ok := c.blocks[position]
	if !ok {
		return scan.BlockEnvelope[tron.Observation]{}, fmt.Errorf("the Tron chain has no block %d", position)
	}
	return block, nil
}

// branch tells sibling blocks at one height apart.
func (c *tronChain) mine(t *testing.T, branch string, observations ...tron.Observation) {
	t.Helper()
	position := c.head + 1
	hash, err := chainhash.Block(chainhash.Tron, fmt.Sprintf("%016x%s", position, strings.Repeat(branch, 24)))
	if err != nil {
		t.Fatal(err)
	}
	block := scan.BlockEnvelope[tron.Observation]{
		Position: position, Hash: hash, ParentHash: c.blocks[c.head].Hash, BlockTime: time.Now().UTC(),
	}
	for index, observation := range observations {
		observation.BlockHash, observation.BlockNumber, observation.TransactionIndex = hash, position, uint64(index)
		block.Observations = append(block.Observations, observation)
	}
	c.blocks[position], c.head = block, position
}

// A sibling chain from above position on: the blocks above it are gone until mined again.
func (c *tronChain) forkAbove(position uint64) {
	for above := position + 1; above <= c.head; above++ {
		delete(c.blocks, above)
	}
	c.head = position
}

// The production scanner over the chain, on the fixture's checkpoint, its rewinds projected by the confirmation worker.
func tronCanonicalScanner(
	t *testing.T, f *tronTRC20SweepFixture, chain *tronChain, projector *confirmationworker.Processor,
) *scan.Scanner[tron.Observation] {
	t.Helper()
	decoder, err := tron.NewDecoder(tron.Asset{ChainAssetID: f.nativeAsset, Decimals: 6},
		map[string]tron.Asset{trc20SweepFixtureContract: {ChainAssetID: f.tokenAsset, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(f.db, canonical.WithAddressMode(f.blockchainID, canonical.AddressExact))
	if err != nil {
		t.Fatal(err)
	}
	scanner, err := scan.NewScanner[tron.Observation](f.db, scan.Envelopes[tron.Observation](chain), decoder, writer, scan.Config{
		Stream: tron.Stream, BlockchainID: f.blockchainID, AllowlistRevision: 1,
		Owner: "tron-canonical-scanner", Provider: "tron-test", LeaseDuration: time.Minute, MaxReorgDepth: 16,
		ReorgProjector: projector, AddressMode: canonical.AddressExact,
	})
	if err != nil {
		t.Fatal(err)
	}
	return scanner
}

func scanAll(t *testing.T, scanner *scan.Scanner[tron.Observation]) scan.Result {
	t.Helper()
	var last scan.Result
	for {
		result, err := scanner.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("scan the Tron chain: %v", err)
		}
		if result.Outcome == scan.OutcomeNoWork {
			return last
		}
		last = result
	}
}

// A Tron sweep leg the scanner has seen included, but not yet confirmed, is reverted by a rewind inside the count and
// comes back in the sibling block. The leg is sent once, settles once, and nothing is charged or set aside.
func TestATronSweepLegIncludedThenRewoundInsideTheCountSettlesOnce(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	deepenCountPolicy(t, f.db, f.blockchainID, 3)
	ctx := context.Background()
	chain := &tronChain{blocks: map[uint64]scan.BlockEnvelope[tron.Observation]{}, head: 1}
	chain.blocks[1] = scan.BlockEnvelope[tron.Observation]{
		Position: 1, Hash: f.text(t, `SELECT block_hash FROM chain_blocks WHERE id = ?`, f.blockID),
		ParentHash: f.seed.blockHash(t, "cd"), BlockTime: time.Now().UTC(),
	}
	confirmations, err := confirmationworker.NewProcessor(f.db, "tron-confirmations")
	if err != nil {
		t.Fatal(err)
	}
	scanner := tronCanonicalScanner(t, f, chain, confirmations)
	// The count's reference must reach the block that holds the fixture's deposit.
	for range 3 {
		chain.mine(t, "aa")
	}
	scanAll(t, scanner)
	f.reserve(t)

	gasHash := f.broadcastNext(t, "gas_top_up")
	deposit := f.deposit.Address()
	topUp := tron.Observation{
		TxHash: gasHash, ContractType: tron.ContractTypeTransfer, From: f.treasury.Address(), To: &deposit,
		ValueSun: fmt.Sprint(trc20FixtureTokenCeilingSun), FeeSun: "100000", Succeeded: true,
	}
	chain.mine(t, "aa", topUp)
	scanAll(t, scanner)
	// Settlement links the leg as soon as the scanner sees it, as the lane's settle task does.
	if err := f.worker.SettleNext(ctx); err != nil {
		t.Fatalf("link the included top-up: %v", err)
	}
	var row struct {
		State     string `gorm:"column:state"`
		Inclusion string `gorm:"column:inclusion"`
	}
	state := func() string {
		if err := f.db.Raw(`
			SELECT state, COALESCE(inclusion_block_hash, '') AS inclusion
			  FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`, f.blockchainID, gasHash).
			Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row.State
	}
	included := chain.blocks[chain.head].Hash
	if got := state(); got != "detected" || row.Inclusion != included {
		t.Fatalf("premise: the top-up is %q in %s, want detected in %s", got, row.Inclusion, included)
	}

	// The sibling takes the top-up one block later, and is the longer chain.
	chain.forkAbove(chain.head - 1)
	chain.mine(t, "bb")
	chain.mine(t, "bb", topUp)
	sibling := chain.blocks[chain.head].Hash
	rewound, err := scanner.RunOnce(ctx)
	if err != nil || rewound.Outcome != scan.OutcomeRewound || rewound.ReorgDepth != 1 {
		t.Fatalf("the scanner's rewind = %+v, %v; want a rewind of the top-up's block", rewound, err)
	}
	if got := state(); got != "reverted" {
		t.Fatalf("premise: the rewind left the top-up %q, want reverted", got)
	}
	// While it is reverted, every lane task runs and none sends, settles, releases or charges anything.
	for range 3 {
		for name, task := range map[string]func(context.Context) error{
			"reserve": f.worker.ReserveNext, "broadcast": f.worker.ProcessNext, "settle": f.worker.SettleNext,
			"expiry": f.worker.TerminaliseExpired, "adopt": f.worker.AdoptLanded, "recover": f.worker.RecoverExpired,
			"unpreparable": f.worker.ReleaseUnpreparableSweeps,
		} {
			if err := task(ctx); err != nil {
				t.Fatalf("the %s task while the top-up is reverted: %v", name, err)
			}
		}
	}

	confirmAll := func() {
		for {
			err := confirmations.ProcessNext(ctx, f.blockchainID, tron.Stream)
			if errors.Is(err, confirmationworker.ErrNoTransaction) {
				return
			}
			if err != nil {
				t.Fatalf("confirm: %v", err)
			}
		}
	}
	// Counted from the sibling's block: one block short of the count, it is not confirmed or settled yet.
	chain.mine(t, "bb")
	scanAll(t, scanner)
	confirmAll()
	if err := f.worker.SettleNext(ctx); err != nil {
		t.Fatalf("settle before the count: %v", err)
	}
	if got := state(); got == "confirmed" || row.Inclusion != sibling {
		t.Fatalf("the top-up is %q in %s, want included in the sibling %s and not yet confirmed", got, row.Inclusion,
			sibling)
	}
	chain.mine(t, "bb")
	scanAll(t, scanner)
	confirmAll()
	if got := state(); got != "confirmed" {
		t.Fatalf("the top-up is %q at the count's depth in the sibling, want confirmed", got)
	}
	if result := f.settle(t); !result.Settled || result.ItemSettled || result.Failed {
		t.Fatalf("the top-up settled as %+v, want settled with the item still open", result)
	}

	if f.broadcaster.calls != 1 {
		t.Fatalf("%d broadcasts, want the top-up sent once", f.broadcaster.calls)
	}
	var spent struct {
		Claims   int64 `gorm:"column:claims"`
		Settled  int64 `gorm:"column:settled"`
		Fees     int64 `gorm:"column:fees"`
		Cases    int64 `gorm:"column:cases"`
		Charged  int64 `gorm:"column:charged"`
		SetAside int64 `gorm:"column:set_aside"`
	}
	if err := f.db.Raw(`
		SELECT (SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND attempt_count <> 1) AS claims,
		       (SELECT count(*) FROM evm_sweep_leg_executions
		         WHERE blockchain_id = ? AND kind = 'gas_top_up' AND status = 'settled') AS settled,
		       (SELECT count(*) FROM evm_sweep_fee_settlements WHERE blockchain_id = ?) AS fees,
		       (SELECT count(*) FROM evm_sweep_reconciliation_cases WHERE blockchain_id = ?)
		     + (SELECT count(*) FROM evm_sweep_canonical_reorg_cases WHERE blockchain_id = ?) AS cases,
		       (SELECT count(*) FROM evm_sweep_items
		         WHERE blockchain_id = ? AND (attempt_count > 0 OR failure_code IS NOT NULL)) AS charged,
		       (SELECT count(*) FROM lane_item_quarantine) AS set_aside`,
		f.blockchainID, f.blockchainID, f.blockchainID, f.blockchainID, f.blockchainID, f.blockchainID).
		Scan(&spent).Error; err != nil {
		t.Fatal(err)
	}
	if spent.Claims != 0 || spent.Settled != 1 || spent.Fees != 1 || spent.Cases != 0 || spent.Charged != 0 ||
		spent.SetAside != 0 {
		t.Fatalf("legs claimed more than once %d, top-ups settled %d, fees settled %d, cases %d, items charged %d, "+
			"set aside %d; want 0, 1, 1, 0, 0, 0", spent.Claims, spent.Settled, spent.Fees, spent.Cases, spent.Charged,
			spent.SetAside)
	}
	// Posted once: no effect of the rewound top-up carries two postings, and its fee is charged once.
	if doubled := f.scalar(t, `
		SELECT count(*) FROM (
		    SELECT posting.chain_effect_id
		      FROM project_asset_postings AS posting
		      JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		      JOIN chain_events AS event ON event.id = effect.event_id
		      JOIN chain_transactions AS transaction ON transaction.id = event.chain_transaction_id
		     WHERE transaction.blockchain_id = ? AND transaction.tx_hash = ?
		     GROUP BY posting.chain_effect_id HAVING count(*) > 1) AS doubled`, f.blockchainID, gasHash); doubled != 0 {
		t.Fatalf("%d effects of the rewound top-up were posted twice", doubled)
	}
	if fees := f.scalar(t, `
		SELECT count(*)
		  FROM project_asset_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events AS event ON event.id = effect.event_id
		  JOIN chain_transactions AS transaction ON transaction.id = event.chain_transaction_id
		 WHERE transaction.blockchain_id = ? AND transaction.tx_hash = ? AND posting.role = 'network_fee'`,
		f.blockchainID, gasHash); fees != 1 {
		t.Fatalf("the rewound top-up's fee was posted %d times, want once", fees)
	}
}
