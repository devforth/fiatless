package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/confirmationworker"

	"github.com/ethereum/go-ethereum/core/types"
)

// The drain world as the canonical scanner reads it. A block's sends land once, at its first read; a sibling chain
// carries the same transactions under its own hashes.
type drainSource struct {
	world  *drainWorld
	mu     sync.Mutex
	blocks map[int64][]chainevm.Observation
	// Zero: the node tags no finalized block; otherwise its tag trails the head by this many.
	finalizedBehind int64
	// A send whose logs it drops: a token call that succeeded and moved nothing.
	logless string
	// Rewrites each observation as it is read; it replaces a slice it changes, never writes into it.
	edit func(*chainevm.Observation)
}

func drainHeader(header *types.Header) scan.BlockHeader {
	return scan.BlockHeader{
		Position: header.Number.Uint64(), Hash: strings.ToLower(header.Hash().Hex()),
		ParentHash: strings.ToLower(header.ParentHash.Hex()), BlockTime: time.Unix(int64(header.Time), 0).UTC(),
	}
}

func (s *drainSource) Heads(context.Context) (scan.Heads, error) {
	head := drainHeader(s.world.Header(s.world.Head()))
	heads := scan.Heads{Observed: scan.Head{Position: head.Position, Hash: head.Hash}, ObservedAt: time.Now().UTC()}
	if s.finalizedBehind > 0 {
		finalized := drainHeader(s.world.Header(int64(head.Position) - s.finalizedBehind))
		heads.Finalized = &scan.Head{Position: finalized.Position, Hash: finalized.Hash}
	}
	return heads, nil
}

func (s *drainSource) Header(_ context.Context, position uint64) (scan.BlockHeader, error) {
	return drainHeader(s.world.Header(int64(position))), nil
}

func (s *drainSource) Block(_ context.Context, position uint64) (scan.BlockEnvelope[chainevm.Observation], error) {
	at := int64(position)
	if at > s.world.Head() {
		return scan.BlockEnvelope[chainevm.Observation]{}, fmt.Errorf("the drain world has no block %d yet", at)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	observations, read := s.blocks[at]
	if !read {
		logIndex := uint64(0)
		for index, send := range s.world.takeBlock(at) {
			observation, err := s.world.land(at, send, uint64(index), &logIndex)
			if err != nil {
				return scan.BlockEnvelope[chainevm.Observation]{}, err
			}
			observations = append(observations, observation)
		}
		s.blocks[at] = observations
	}
	header := drainHeader(s.world.Header(at))
	envelope := scan.BlockEnvelope[chainevm.Observation]{
		Position: position, Hash: header.Hash, ParentHash: header.ParentHash, BlockTime: header.BlockTime,
	}
	for _, observation := range observations {
		observation.BlockHash, observation.BlockNumber = header.Hash, position
		if observation.TxHash == s.logless {
			observation.Logs = nil
		}
		if s.edit != nil {
			s.edit(&observation)
		}
		envelope.Observations = append(envelope.Observations, observation)
	}
	return envelope, nil
}

// The production scanner over the drain world, with the confirmation worker projecting its rewinds.
func (f *drainFixture) canonicalScanner(t *testing.T) *scan.Scanner[chainevm.Observation] {
	t.Helper()
	return f.canonicalScannerOver(t, &drainSource{world: f.world, blocks: map[int64][]chainevm.Observation{}})
}

func (f *drainFixture) canonicalScannerOver(t *testing.T, source *drainSource) *scan.Scanner[chainevm.Observation] {
	t.Helper()
	scanner, err := scan.NewScanner[chainevm.Observation](f.db, scan.Envelopes[chainevm.Observation](source),
		f.scanner.decoder, f.scanner.writer, scan.Config{
			Stream: chainevm.Stream, BlockchainID: f.asset.BlockchainID, AllowlistRevision: drainRevision,
			Owner: "drain-canonical-scanner", Provider: "drain", LeaseDuration: time.Minute, MaxReorgDepth: 64,
			ReorgProjector: f.confirmations, AddressMode: canonical.AddressCaseInsensitive,
		})
	if err != nil {
		t.Fatal(err)
	}
	return scanner
}

// One mined block and one scanned block per call.
func mineAndScan(ctx context.Context, world *drainWorld, scanner *scan.Scanner[chainevm.Observation]) (scan.Result, error) {
	world.advanceHead(world.Head() + 1)
	return scanner.RunOnce(ctx)
}

// A sweep leg the scanner has seen included, but not yet confirmed, is reverted by a rewind inside the count and comes
// back in the sibling block. The leg is sent once, settles once, and nothing is charged or set aside.
func TestASweepLegIncludedThenRewoundInsideTheCountSettlesOnce(t *testing.T) {
	f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
	ctx := context.Background()
	scanner := f.canonicalScanner(t)
	f.planAll(t)
	for range 4 {
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.sweeps.ProcessNext(ctx); err != nil {
		t.Fatalf("send the first leg: %v", err)
	}
	if len(f.world.Sent()) != 1 {
		t.Fatalf("premise: %d legs sent, want one", len(f.world.Sent()))
	}
	txHash := strings.ToLower(f.world.Sent()[0].Hash().Hex())
	tip := f.tip(t)
	for range 3 {
		if _, err := mineAndScan(ctx, f.world, scanner); err != nil {
			t.Fatalf("scan the leg's block and two above it: %v", err)
		}
	}
	var row struct {
		State     string `gorm:"column:state"`
		Inclusion string `gorm:"column:inclusion"`
	}
	state := func() string {
		if err := f.db.Raw(`
			SELECT state, COALESCE(inclusion_block_hash, '') AS inclusion
			  FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
			f.asset.BlockchainID, txHash).Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row.State
	}
	if got := state(); (got != "detected" && got != "confirming") ||
		row.Inclusion != strings.ToLower(f.world.Header(tip+1).Hash().Hex()) {
		t.Fatalf("premise: the leg's transaction is %q in %s, want included in block %d and unconfirmed",
			got, row.Inclusion, tip+1)
	}
	included := row.Inclusion

	f.world.fork(tip)
	rewound, err := scanner.RunOnce(ctx)
	if err != nil || rewound.Outcome != scan.OutcomeRewound || rewound.ReorgDepth != 3 {
		t.Fatalf("the scanner's rewind = %+v, %v; want a rewind of the three blocks", rewound, err)
	}
	if got := state(); got != "reverted" {
		t.Fatalf("premise: the rewind left the leg's transaction %q, want reverted", got)
	}
	// Counted from the sibling's block: one block short of the count, the leg is neither confirmed nor settled.
	f.world.advanceHead(tip + drainRequired - 1)
	for {
		result, err := scanner.RunOnce(ctx)
		if err != nil {
			t.Fatalf("scan the sibling chain: %v", err)
		}
		if result.Outcome == scan.OutcomeNoWork {
			break
		}
	}
	for {
		err := f.confirmations.ProcessNext(ctx, f.asset.BlockchainID, confirmationTestStream)
		if errors.Is(err, confirmationworker.ErrNoTransaction) {
			break
		}
		if err != nil {
			t.Fatalf("confirm: %v", err)
		}
	}
	if err := f.sweeps.SettleNext(ctx); err != nil {
		t.Fatalf("settle before the count: %v", err)
	}
	if got := state(); got == "confirmed" || row.Inclusion == included {
		t.Fatalf("the leg's transaction is %q in %s one block short of the count, want included in the sibling "+
			"and not yet confirmed", got, row.Inclusion)
	}

	tally := f.run(2*time.Minute, map[string]func(context.Context) error{
		"scan": func(ctx context.Context) error {
			f.world.advanceHead(f.world.Head() + 1)
			for {
				result, err := scanner.RunOnce(ctx)
				if err != nil || result.Outcome == scan.OutcomeNoWork {
					return err
				}
			}
		},
	}, func() bool { return f.sweepsSettled(t) })
	report := f.sweepReport(t) + "\ntask errors:\n" + tally.String()
	if !f.sweepsSettled(t) {
		t.Fatalf("the sweeps did not settle after the rewind:\n%s", report)
	}
	if got := state(); got != "confirmed" || row.Inclusion == included ||
		row.Inclusion != strings.ToLower(f.world.Header(tip+1).Hash().Hex()) {
		t.Fatalf("the leg's transaction is %q in %s after it came back, want confirmed in the sibling block:\n%s",
			got, row.Inclusion, report)
	}
	if calls, sent := f.world.SendCalls(), len(f.world.Sent()); calls != 3 || sent != 3 || len(f.world.Refused()) != 0 {
		t.Fatalf("%d send calls for %d transactions (%v refused), want each leg sent once:\n%s",
			calls, sent, f.world.Refused(), report)
	}
	var spent struct {
		Claims   int64 `gorm:"column:claims"`
		Settled  int64 `gorm:"column:settled"`
		Fees     int64 `gorm:"column:fees"`
		Cases    int64 `gorm:"column:cases"`
		SetAside int64 `gorm:"column:set_aside"`
	}
	if err := f.db.Raw(`
		SELECT (SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND attempt_count <> 1) AS claims,
		       (SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND status = 'settled') AS settled,
		       (SELECT count(*) FROM evm_sweep_fee_settlements WHERE blockchain_id = ?) AS fees,
		       (SELECT count(*) FROM evm_sweep_reconciliation_cases WHERE blockchain_id = ?)
		     + (SELECT count(*) FROM evm_sweep_canonical_reorg_cases WHERE blockchain_id = ?) AS cases,
		       (SELECT count(*) FROM lane_item_quarantine) AS set_aside`,
		f.asset.BlockchainID, f.asset.BlockchainID, f.asset.BlockchainID, f.asset.BlockchainID,
		f.asset.BlockchainID).Scan(&spent).Error; err != nil {
		t.Fatal(err)
	}
	if spent.Claims != 0 || spent.Settled != 3 || spent.Fees != 3 || spent.Cases != 0 || spent.SetAside != 0 {
		t.Fatalf("legs claimed more than once %d, settled %d, fees settled %d, cases %d, set aside %d; "+
			"want 0, 3, 3, 0, 0:\n%s", spent.Claims, spent.Settled, spent.Fees, spent.Cases, spent.SetAside, report)
	}
	if charged := f.scalar(t, drainChargedItems, f.asset.BlockchainID); charged != 0 {
		t.Fatalf("the rewind charged %d item attempts:\n%s", charged, report)
	}
	// Posted once: no effect of the rewound transaction carries two postings, and its fee is charged once.
	if doubled := f.scalar(t, `
		SELECT count(*) FROM (
		    SELECT posting.chain_effect_id
		      FROM project_asset_postings AS posting
		      JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		      JOIN chain_events AS event ON event.id = effect.event_id
		      JOIN chain_transactions AS transaction ON transaction.id = event.chain_transaction_id
		     WHERE transaction.blockchain_id = ? AND transaction.tx_hash = ?
		     GROUP BY posting.chain_effect_id HAVING count(*) > 1) AS doubled`,
		f.asset.BlockchainID, txHash); doubled != 0 {
		t.Fatalf("%d effects of the rewound leg were posted twice:\n%s", doubled, report)
	}
	if fees := f.scalar(t, `
		SELECT count(*)
		  FROM project_asset_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events AS event ON event.id = effect.event_id
		  JOIN chain_transactions AS transaction ON transaction.id = event.chain_transaction_id
		 WHERE transaction.blockchain_id = ? AND transaction.tx_hash = ? AND posting.role = 'network_fee'`,
		f.asset.BlockchainID, txHash); fees != 1 {
		t.Fatalf("the rewound leg's fee was posted %d times, want once:\n%s", fees, report)
	}
}
