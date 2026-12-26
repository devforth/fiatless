package treasuryreaders

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Answers SolidifiedHead from a script, one head per call, and the state it holds at the time.
type tronNode struct {
	heads  []int64
	hash   func(int64) string
	native *big.Int
	staked *big.Int
	token  *big.Int
	// The block the TRX balance is answered at; nil names the block asked for, as a node ignoring it would.
	since func(asked scan.Head) scan.Head
	// Set, the TRX balance is bound to no block, as a node without balance history answers.
	unbound  error
	headErr  error
	tokenErr error
	// Set, the token's balance answers only when its read's context ends, as a node a plan paces may.
	tokenHeld bool
	calls     int
	// Where the TRX balance was asked.
	asked []int64
}

func (n *tronNode) SolidifiedHead(ctx context.Context) (scan.Head, error) {
	n.calls++
	if n.headErr != nil {
		return scan.Head{}, n.headErr
	}
	if err := ctx.Err(); err != nil {
		return scan.Head{}, err
	}
	position := n.heads[0]
	n.heads = n.heads[1:]
	return scan.Head{Position: uint64(position), Hash: n.hash(position)}, nil
}

func (n *tronNode) Account(_ context.Context, address string, at scan.Head) (TronAccount, error) {
	n.calls++
	n.asked = append(n.asked, int64(at.Position))
	if address != tronFamily.treasury {
		return TronAccount{}, errors.New("not the treasury")
	}
	if n.unbound != nil {
		return TronAccount{Spendable: n.native, Staked: n.staked, Unbound: n.unbound}, nil
	}
	since := at
	if n.since != nil {
		since = n.since(at)
	}
	return TronAccount{Spendable: n.native, Staked: n.staked, Since: since}, nil
}

func (n *tronNode) TRC20Balance(ctx context.Context, contract, holder string) (*big.Int, error) {
	n.calls++
	if contract != tronFamily.token || holder != tronFamily.treasury {
		return nil, errors.New("not the treasury's token")
	}
	if n.tokenHeld {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return n.token, n.tokenErr
}

// Reads between solidified heads 100 and 102, then 125 and 126.
func (f *fixture) tronReader(t *testing.T, node *tronNode) *Tron {
	t.Helper()
	if node.hash == nil {
		node.hash = f.family.hash
	}
	if node.heads == nil {
		node.heads = []int64{100, 102, 125, 126}
	}
	reader, err := NewTron(f.db, f.networkID, node)
	if err != nil {
		t.Fatal(err)
	}
	return reader
}

// The scanner holds the default pair's window: its later head and a lagging backend's reach past it.
const tronScanned = 126 + TronBackendLagBlocks

func (f *fixture) runTron(t *testing.T, reader *Tron) error {
	t.Helper()
	return asRuntime(t, f.db, func(runtime *gorm.DB) error {
		reader.db = runtime
		return reader.Run(context.Background())
	})
}

func tronBalances() *tronNode {
	return &tronNode{native: big.NewInt(5_000_000), staked: big.NewInt(4_000_000_000), token: big.NewInt(7_250_000)}
}

// As java-tron with balance history answers for a treasury whose TRX last changed in block position.
func lastMovedAt(position int64) func(scan.Head) scan.Head {
	return func(scan.Head) scan.Head {
		return scan.Head{Position: uint64(position), Hash: tronFamily.hash(position)}
	}
}

// A node with balance history, for a treasury last moved in block 60.
func tronHistory() *tronNode {
	node := tronBalances()
	node.since = lastMovedAt(60)
	return node
}

// The asset's recorded stake, or NULL.
func (f *fixture) stakedOf(t *testing.T, asset uuid.UUID) string {
	t.Helper()
	var staked []string
	if err := f.db.Raw(`
		SELECT COALESCE(trim_scale(staked_balance)::text, 'NULL')
		  FROM treasury_custody WHERE blockchain_id = ? AND chain_asset_id = ?`,
		f.networkID, asset).Scan(&staked).Error; err != nil || len(staked) != 1 {
		t.Fatalf("read the staked balance: %v (%d rows)", err, len(staked))
	}
	return staked[0]
}

// Runs the reader tick by tick, each tick clean.
func (f *fixture) runTronTicks(t *testing.T, reader *Tron, ticks int) {
	t.Helper()
	for range ticks {
		if err := f.runTron(t, reader); err != nil {
			t.Fatal(err)
		}
	}
}

// TRX the node answers at a block is kept on its first read, at its later head with its stake (no minutes of
// "Not read yet" after a start); a token is kept only when the next tick's read agrees, at its later head.
// The TRX balance is asked at each read's first head, and a later read of the same balance keeps the earlier position.
func TestTronKeepsTRXOnItsFirstReadAndATokenOnTheNextAgreeingOne(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	f.scanThrough(t, tronScanned, nil)
	node := tronHistory()
	node.staked = big.NewInt(4_100_000_000)
	reader := f.tronReader(t, node)
	f.runTronTicks(t, reader, 1)
	f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
	if staked := f.stakedOf(t, f.native); staked != "4100" {
		t.Fatalf("the native stake = %s, want the first read's 4100", staked)
	}
	f.requireNoCustody(t, f.token)
	node.staked = big.NewInt(4_000_000_000)
	f.runTronTicks(t, reader, 1)
	f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
	f.requireCustody(t, f.token, 126, f.family.hash(126), "7.25")
	if staked := f.stakedOf(t, f.native); staked != "4000" {
		t.Fatalf("the native stake = %s, want the second read's 4000", staked)
	}
	if staked := f.stakedOf(t, f.token); staked != "NULL" {
		t.Fatalf("a token recorded a stake of %s", staked)
	}
	if !slices.Equal(node.asked, []int64{100, 125}) {
		t.Fatalf("the TRX balance was asked at %v, want each read's first head: [100 125]", node.asked)
	}
}

// Kept only once the scanner holds the window through a lagging backend's reach past the later head; no new read is
// taken meanwhile.
func TestTronWaitsForTheScannerToHoldTheWindow(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	node := tronHistory()
	node.heads = []int64{100, 102, 125, 126, 150, 151}
	reader := f.tronReader(t, node)
	// Short of the first read's later head, so TRX waits too.
	f.scanThrough(t, 101, nil)
	f.runTronTicks(t, reader, 3)
	if node.calls != 8 {
		t.Fatalf("the node was asked %d times, want only the two reads' 8 while the scanner is short", node.calls)
	}
	f.requireNoCustody(t, f.native)
	f.requireNoCustody(t, f.token)

	// A halted scanner holds nothing it can vouch for.
	f.scanThrough(t, tronScanned, nil)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET halted_at = now(), halt_reason = 'test_halt' WHERE blockchain_id = ?`,
		f.networkID)
	f.runTronTicks(t, reader, 1)
	f.requireNoCustody(t, f.native)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET halted_at = NULL, halt_reason = NULL WHERE blockchain_id = ?`, f.networkID)
	f.runTronTicks(t, reader, 1)
	f.requireCustody(t, f.native, 126, f.family.hash(126), "5")
	f.requireCustody(t, f.token, 126, f.family.hash(126), "7.25")
	if node.calls != 8 {
		t.Fatalf("the node was asked %d times, want the one pair kept", node.calls)
	}
}

// A pair whose closing head is more than a day of blocks past the scanner is dropped by name, and the next ticks read
// again; at a day it waits, and so it does under a halt, which leaves no position to measure from.
func TestTronDropsAPairWhoseHeadTheScannerCannotReach(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	const scanned = 150
	f.scanThrough(t, scanned, nil)
	halt := func(at, reason any) {
		testutil.MustExec(t, f.db, `
			UPDATE chain_sync_checkpoints SET halted_at = ?::timestamptz, halt_reason = ? WHERE blockchain_id = ?`,
			at, reason, f.networkID)
	}
	node := tronHistory()
	node.heads = []int64{100, 102, 125, scanned + TronMaxLead + 1, 126, 127, 128, scanned + TronMaxLead, 129}
	reader := f.tronReader(t, node)
	f.runTronTicks(t, reader, 1)
	halt("now", "test_halt")
	f.runTronTicks(t, reader, 2)
	if len(node.heads) != 5 {
		t.Fatalf("%d heads left, want 5: a halted scanner takes no new read", len(node.heads))
	}
	halt(nil, nil)
	if err := f.runTron(t, reader); !errors.Is(err, depositrecon.ErrReadingAheadOfScanner) {
		t.Fatalf("a head a day and a block past the scanner = %v, want the pair dropped by name", err)
	}
	f.runTronTicks(t, reader, 3)
	if len(node.heads) != 1 {
		t.Fatalf("%d heads left, want 1: the next pair, a day ahead, waits", len(node.heads))
	}
}

// The node answers the TRX balance as unchanged since block 90: a movement after it, up to a read's later head, could
// hide in that read, which is then dropped; the first read (to 102) keeps one at 126. Another address's movement
// hides nothing. The tokens' window would drop 127.
func TestTronDropsATRXReadingAMovementCouldHideIn(t *testing.T) {
	for _, tc := range []struct {
		at   int64
		kept bool
	}{{90, true}, {91, false}, {126, true}, {127, true}} {
		f := seedNetwork(t, tronFamily)
		f.scanThrough(t, tronScanned, nil)
		f.movement(t, tc.at, f.native, tronFamily.treasury, "1")
		f.movement(t, tc.at, f.token, tronFamily.ours, "1")
		node := tronBalances()
		node.since = lastMovedAt(90)
		f.runTronTicks(t, f.tronReader(t, node), 2)
		if tc.kept {
			f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
		} else {
			f.requireNoCustody(t, f.native)
		}
		f.requireCustody(t, f.token, 126, f.family.hash(126), "7.25")
	}
}

// A token balance names no block: its backend may lag the first head (300) or lead the later one (326) by 100 blocks.
func TestTronDropsATokenReadingALaggingBackendCouldHideAMovementFrom(t *testing.T) {
	for _, tc := range []struct {
		at   int64
		kept bool
	}{{200, true}, {201, false}, {426, false}, {427, true}} {
		f := seedNetwork(t, tronFamily)
		f.scanThrough(t, 427, nil)
		f.movement(t, tc.at, f.token, tronFamily.treasury, "1")
		f.movement(t, tc.at, f.native, tronFamily.ours, "1")
		node := tronHistory()
		node.heads = []int64{300, 302, 325, 326}
		f.runTronTicks(t, f.tronReader(t, node), 2)
		if tc.kept {
			f.requireCustody(t, f.token, 326, f.family.hash(326), "7.25")
		} else {
			f.requireNoCustody(t, f.token)
		}
		f.requireCustody(t, f.native, 302, f.family.hash(302), "5")
	}
}

// A node without balance history: the pair's TRX, the solidified account's, is kept as a token's, at the later head
// with its stake. The first read names the fallback with its cause.
func TestTronKeepsTRXAsATokenWhereTheNodeGivesNoBalanceAtABlock(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	f.scanThrough(t, tronScanned, nil)
	node := tronBalances()
	node.unbound = errors.New("no balance history")
	reader := f.tronReader(t, node)
	if err := f.runTron(t, reader); !errors.Is(err, ErrTRXCustodyFallback) || !errors.Is(err, node.unbound) {
		t.Fatalf("the first read = %v, want the fallback named with its cause", err)
	}
	f.requireNoCustody(t, f.native)
	f.runTronTicks(t, reader, 1)
	f.requireCustody(t, f.native, 126, f.family.hash(126), "5")
	f.requireCustody(t, f.token, 126, f.family.hash(126), "7.25")
	if staked := f.stakedOf(t, f.native); staked != "4000" {
		t.Fatalf("the native stake = %s, want the second read's 4000", staked)
	}
}

// TRX that both reads left unbound is kept as a token's: a movement from 100 blocks before the first head (300)
// through 100 after the later one (326) could hide in it. A read bound to a block keeps TRX on its own, at its later
// head (302 or 326), where a movement at 426 is still to come.
func TestTronDropsAnUnboundTRXReadingAMovementCouldHideIn(t *testing.T) {
	for _, tc := range []struct {
		unbound [2]bool
		at      int64
		keptAt  int64
	}{
		{[2]bool{true, true}, 200, 326}, {[2]bool{true, true}, 201, 0},
		{[2]bool{true, true}, 426, 0}, {[2]bool{true, true}, 427, 326},
		{[2]bool{true, false}, 200, 326}, {[2]bool{true, false}, 426, 326},
		{[2]bool{false, true}, 200, 302}, {[2]bool{false, true}, 426, 302},
	} {
		f := seedNetwork(t, tronFamily)
		f.scanThrough(t, 427, nil)
		f.movement(t, tc.at, f.native, tronFamily.treasury, "1")
		f.movement(t, tc.at, f.token, tronFamily.ours, "1")
		node := tronBalances()
		// A bound read names the movement, or a block before the heads.
		node.since = lastMovedAt(60)
		if tc.at < 300 {
			node.since = lastMovedAt(tc.at)
		}
		node.heads = []int64{300, 302, 325, 326}
		reader := f.tronReader(t, node)
		for read, unbound := range tc.unbound {
			node.unbound = nil
			if unbound {
				node.unbound = errors.New("no balance history")
			}
			if err := f.runTron(t, reader); err != nil && !errors.Is(err, ErrTRXCustodyFallback) {
				t.Fatalf("unbound %v, a movement at %d: read %d = %v", tc.unbound, tc.at, read+1, err)
			}
		}
		if tc.keptAt != 0 {
			f.requireCustody(t, f.native, tc.keptAt, f.family.hash(tc.keptAt), "5")
		} else if row := f.custody(t, f.native); row != nil {
			t.Fatalf("unbound %v, a movement at %d: kept %s at %d", tc.unbound, tc.at, row.Balance, row.Position)
		}
		f.requireCustody(t, f.token, 326, f.family.hash(326), "7.25")
	}
}

// Named once per start, not on every tick.
func TestTronNamesTheTRXFallbackOncePerStart(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	f.scanThrough(t, 176+TronBackendLagBlocks, nil)
	node := tronBalances()
	node.unbound = errors.New("no balance history")
	node.heads = []int64{100, 102, 125, 126, 150, 151, 175, 176, 200, 201}
	reader := f.tronReader(t, node)
	named := 0
	for range 4 {
		if err := f.runTron(t, reader); errors.Is(err, ErrTRXCustodyFallback) {
			named++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	f.requireCustody(t, f.native, 126, f.family.hash(126), "5")
	if named != 1 {
		t.Fatalf("four ticks named the fallback %d times, want once", named)
	}
	if err := f.runTron(t, f.tronReader(t, node)); !errors.Is(err, ErrTRXCustodyFallback) {
		t.Fatalf("the next start's first read = %v, want the fallback named", err)
	}
}

// A balance answered at a block after the one asked for, or at its height on another chain, is not the asked block's.
// An earlier block is the last the balance changed in.
func TestTronRefusesATRXBalanceAnsweredAtAnotherBlock(t *testing.T) {
	for name, tc := range map[string]struct {
		since func(scan.Head) scan.Head
		// The refusal for a read asked at a head; nil when the answer is kept.
		refused func(asked int64) string
	}{
		"a later block": {
			since: func(asked scan.Head) scan.Head { return scan.Head{Position: asked.Position + 1, Hash: asked.Hash} },
			refused: func(asked int64) string {
				return fmt.Sprintf("answered the balance at block %d (%s), not at block %d (%s)",
					asked+1, tronFamily.hash(asked), asked, tronFamily.hash(asked))
			},
		},
		"another chain's block at the height": {
			since: func(asked scan.Head) scan.Head {
				return scan.Head{Position: asked.Position, Hash: tronFamily.hash(int64(asked.Position) + 1_000_000)}
			},
			refused: func(asked int64) string {
				return fmt.Sprintf("answered the balance at block %d (%s), not at block %d (%s)",
					asked, tronFamily.hash(asked+1_000_000), asked, tronFamily.hash(asked))
			},
		},
		"an earlier block": {since: lastMovedAt(60)},
	} {
		f := seedNetwork(t, tronFamily)
		f.scanThrough(t, tronScanned, nil)
		node := tronBalances()
		node.since = tc.since
		reader := f.tronReader(t, node)
		for _, asked := range []int64{100, 125} {
			err := f.runTron(t, reader)
			if tc.refused == nil && err != nil || tc.refused != nil &&
				(err == nil || !strings.Contains(err.Error(), tc.refused(asked))) {
				t.Fatalf("%s: the read at %d = %v", name, asked, err)
			}
		}
		if tc.refused == nil {
			f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
		} else {
			f.requireNoCustody(t, f.native)
		}
		f.requireCustody(t, f.token, 126, f.family.hash(126), "7.25")
	}
}

// java-tron names the block asked for only when the balance changed in it, or answers 0 there with no record of the
// account.
func TestTronRefusesAnAnswerAtTheBlockAskedWhereTheTreasuryDidNotMove(t *testing.T) {
	// The first read is answered at its own block, and the second as unchanged since it.
	firstAtItsBlock := func(asked scan.Head) scan.Head {
		if asked.Position == 100 {
			return asked
		}
		return scan.Head{Position: 100, Hash: tronFamily.hash(100)}
	}
	secondAtItsBlock := func(asked scan.Head) scan.Head {
		if asked.Position == 125 {
			return asked
		}
		return scan.Head{Position: 60, Hash: tronFamily.hash(60)}
	}
	for _, tc := range []struct {
		name  string
		since func(scan.Head) scan.Head
		moved bool
		sun   int64
		// Empty when no read is kept; refusal names the read that is not.
		kept, refusal string
		keptAt        int64
	}{
		{name: "moved in the block asked", since: firstAtItsBlock, moved: true, sun: 5_000_000, kept: "5"},
		// The second read, answered as unchanged since 100, is judged on its own.
		{name: "did not move there", since: firstAtItsBlock, sun: 5_000_000, kept: "5", keptAt: 126,
			refusal: "answered the balance at block 100 as changed in it"},
		{name: "the second read, where nothing moved", since: secondAtItsBlock, sun: 5_000_000, kept: "5",
			refusal: "answered the balance at block 125 as changed in it"},
		{name: "no record of the account", since: firstAtItsBlock, sun: 0, kept: "0"},
	} {
		f := seedNetwork(t, tronFamily)
		f.scanThrough(t, tronScanned, nil)
		if tc.moved {
			f.movement(t, 100, f.native, tronFamily.treasury, "5")
		}
		node := tronBalances()
		node.native, node.since = big.NewInt(tc.sun), tc.since
		reader := f.tronReader(t, node)
		err := errors.Join(f.runTron(t, reader), f.runTron(t, reader))
		if tc.refusal != "" && (err == nil || !strings.Contains(err.Error(), tc.refusal)) || tc.refusal == "" && err != nil {
			t.Fatalf("%s: the reads = %v, want %q", tc.name, err, tc.refusal)
		}
		if tc.kept == "" {
			f.requireNoCustody(t, f.native)
		} else {
			at := max(tc.keptAt, 102)
			f.requireCustody(t, f.native, at, f.family.hash(at), tc.kept)
		}
		f.requireCustody(t, f.token, 126, f.family.hash(126), "7.25")
	}
}

// The node says the balance has not changed since the block it names; a movement of ours after that block says it
// has, so that read may be stale. Each read is kept on its own named block (the first to 102, the second to 126), and
// the earlier one's position stays while the balance is the same.
func TestTronKeepsTRXOnlyWhileNothingMovedSinceTheBlockTheNodeNamed(t *testing.T) {
	for _, tc := range []struct {
		first, second, at int64
		keptAt            int64
	}{
		{90, 90, 90, 102},
		{90, 90, 91, 0},
		{90, 95, 92, 126},
		{95, 90, 92, 102},
		{90, 95, 90, 102},
	} {
		f := seedNetwork(t, tronFamily)
		f.scanThrough(t, tronScanned, nil)
		f.movement(t, tc.at, f.native, tronFamily.treasury, "1")
		node := tronBalances()
		node.since = func(asked scan.Head) scan.Head {
			named := tc.first
			if asked.Position > 100 {
				named = tc.second
			}
			return scan.Head{Position: uint64(named), Hash: tronFamily.hash(named)}
		}
		f.runTronTicks(t, f.tronReader(t, node), 2)
		if tc.keptAt != 0 {
			f.requireCustody(t, f.native, tc.keptAt, f.family.hash(tc.keptAt), "5")
		} else if row := f.custody(t, f.native); row != nil {
			t.Fatalf("named %d then %d with a movement at %d: kept %s at %d", tc.first, tc.second, tc.at,
				row.Balance, row.Position)
		}
	}
}

// A backend stale on both ticks answers what the treasury held before a payout at 97 (6 TRX,
// 8.25 tokens) under fresh heads, 100/102 then 120/122. Its TRX answer names the block it last saw the balance change
// in, before the payout, or it cannot answer at a block it lacks and the TRX is kept as a token's, or it ignores the
// block and names the one asked; its token answer names no block.
func TestTronKeepsNoReadingABackendStaleOnBothTicksGave(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payout  bool
		since   func(scan.Head) scan.Head
		unbound error
		refusal string
	}{
		{name: "nothing moved, so the same answers are the chain's", since: lastMovedAt(95)},
		{name: "a payout at 97", payout: true, since: lastMovedAt(95)},
		{name: "a payout at 97, and a backend lacking the block", payout: true,
			unbound: errors.New("number: 100 is not found"), refusal: "number: 100 is not found"},
		{name: "a payout at 97, and a node ignoring the block", payout: true,
			refusal: "answered the balance at block 100 as changed in it"},
	} {
		f := seedNetwork(t, tronFamily)
		f.scanThrough(t, 122+TronBackendLagBlocks, nil)
		if tc.payout {
			f.movement(t, 97, f.native, tronFamily.treasury, "-1")
			f.movement(t, 97, f.token, tronFamily.treasury, "-1")
		}
		node := tronBalances()
		node.native, node.token, node.unbound = big.NewInt(6_000_000), big.NewInt(8_250_000), tc.unbound
		node.heads = []int64{100, 102, 120, 122}
		node.since = tc.since
		reader := f.tronReader(t, node)
		err := errors.Join(f.runTron(t, reader), f.runTron(t, reader))
		if tc.refusal == "" && err != nil || tc.refusal != "" && (err == nil || !strings.Contains(err.Error(), tc.refusal)) {
			t.Fatalf("%s: the ticks = %v, want %q", tc.name, err, tc.refusal)
		}
		if !tc.payout {
			f.requireCustody(t, f.native, 102, f.family.hash(102), "6")
			f.requireCustody(t, f.token, 122, f.family.hash(122), "8.25")
			continue
		}
		for _, asset := range []uuid.UUID{f.native, f.token} {
			if row := f.custody(t, asset); row != nil {
				t.Fatalf("%s: kept %s at %d from a backend stale on both ticks", tc.name, row.Balance, row.Position)
			}
		}
	}
}

// The heads come from backends stuck at 100/102 then 102/103, while the balances come from fresh
// ones that already hold a deposit of 1 made at 110. A node with balance history answers TRX at the heads' own
// blocks, where the chain holds 5; one ignoring the block answers 6 and names the block asked; one without history
// answers 6 at no block. The token balance, 8.25, names no block and is dropped.
func TestTronKeepsNoReadingStuckHeadsGave(t *testing.T) {
	for _, tc := range []struct {
		name    string
		since   func(scan.Head) scan.Head
		unbound error
		sun     int64
		refusal string
	}{
		{name: "a node with balance history", since: lastMovedAt(50), sun: 5_000_000},
		{name: "a node ignoring the block", sun: 6_000_000, refusal: "answered the balance at block 100 as changed in it"},
		{name: "a node without balance history", unbound: errors.New("no balance history"), sun: 6_000_000,
			refusal: "tron_trx_custody_fallback"},
	} {
		f := seedNetwork(t, tronFamily)
		f.scanThrough(t, 103+TronBackendLagBlocks, nil)
		f.movement(t, 110, f.native, tronFamily.treasury, "1")
		f.movement(t, 110, f.token, tronFamily.treasury, "1")
		node := tronBalances()
		node.native, node.token, node.since, node.unbound = big.NewInt(tc.sun), big.NewInt(8_250_000), tc.since,
			tc.unbound
		node.heads = []int64{100, 102, 102, 103}
		reader := f.tronReader(t, node)
		err := errors.Join(f.runTron(t, reader), f.runTron(t, reader))
		if tc.refusal == "" && err != nil || tc.refusal != "" && (err == nil || !strings.Contains(err.Error(), tc.refusal)) {
			t.Fatalf("%s: the ticks = %v, want %q", tc.name, err, tc.refusal)
		}
		if tc.refusal == "" {
			f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
		} else {
			f.requireNoCustody(t, f.native)
		}
		if !slices.Equal(node.asked, []int64{100, 102}) {
			t.Fatalf("%s: the TRX balance was asked at %v, want the stuck heads' own blocks [100 102]", tc.name,
				node.asked)
		}
		if row := f.custody(t, f.token); row != nil {
			t.Fatalf("%s: kept %s at %d from stuck heads; at 103 the chain holds 7.25", tc.name, row.Balance,
				row.Position)
		}
	}
}

// A first read the next one contradicts is dropped with it, and the tick after starts a new pair. The first answer
// comes from a history that missed the payout at 97, so its own TRX window holds the payout; the second read's TRX,
// unchanged since the payout, is kept on its own, and the token waits for the next agreeing pair.
func TestTronKeepsNoReadingALaggingBackendGave(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	f.scanThrough(t, 176+TronBackendLagBlocks, nil)
	f.movement(t, 97, f.native, tronFamily.treasury, "-1")
	node := tronBalances()
	node.heads = []int64{100, 102, 125, 126, 150, 151, 175, 176}
	reader := f.tronReader(t, node)
	for tick, sun := range []int64{6_000_000, 5_000_000, 5_000_000} {
		node.native, node.since = big.NewInt(sun), lastMovedAt(97)
		if tick == 0 {
			node.since = lastMovedAt(95)
		}
		f.runTronTicks(t, reader, 1)
		if row := f.custody(t, f.token); row != nil {
			t.Fatalf("tick %d kept %s at %d, from a pair a lagging backend answered", tick+1, row.Balance,
				row.Position)
		}
		if row := f.custody(t, f.native); tick == 0 && row != nil {
			t.Fatalf("tick 1 kept %s at %d from a history that missed the payout", row.Balance, row.Position)
		}
	}
	f.requireCustody(t, f.native, 126, f.family.hash(126), "5")
	f.runTronTicks(t, reader, 1)
	f.requireCustody(t, f.native, 126, f.family.hash(126), "5")
	f.requireCustody(t, f.token, 176, f.family.hash(176), "7.25")
}

// A second read whose heads come before the first's does not follow it; a backend behind the rest answered it.
func TestTronKeepsAPairOnlyWhenTheSecondReadFollowsTheFirst(t *testing.T) {
	for _, tc := range []struct {
		secondFrom int64
		kept       bool
	}{{101, false}, {102, true}} {
		f := seedNetwork(t, tronFamily)
		f.scanThrough(t, tronScanned, nil)
		node := tronHistory()
		node.heads = []int64{100, 102, tc.secondFrom, 126}
		f.runTronTicks(t, f.tronReader(t, node), 2)
		f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
		if tc.kept {
			f.requireCustody(t, f.token, 126, f.family.hash(126), "7.25")
		} else {
			f.requireNoCustody(t, f.token)
		}
	}
}

// Every head must be the scanner's canonical block, or the node read another chain, which is said.
func TestTronDropsAReadingOffTheCanonicalChain(t *testing.T) {
	for _, forked := range []int64{100, 102, 125, 126} {
		f := seedNetwork(t, tronFamily)
		node := tronHistory()
		node.hash = func(position int64) string {
			if position == forked {
				return f.family.hash(position + 1_000_000)
			}
			return f.family.hash(position)
		}
		f.scanThrough(t, tronScanned, nil)
		reader := f.tronReader(t, node)
		want := fmt.Sprintf("block %d (%s) is not the scanner's canonical block", forked, node.hash(forked))
		if err := errors.Join(f.runTron(t, reader), f.runTron(t, reader)); err == nil ||
			!strings.Contains(err.Error(), want) {
			t.Fatalf("a reading off the canonical chain at %d = %v, want it named", forked, err)
		}
		// The other read, off no fork, keeps TRX at its own later head.
		at := int64(126)
		if forked > 102 {
			at = 102
		}
		f.requireCustody(t, f.native, at, f.family.hash(at), "5")
		f.requireNoCustody(t, f.token)
	}
}

// A failed read records nothing and the next tick reads again; an asset either read of the pair missed is not kept.
func TestTronRecordsNothingANodeFailedToRead(t *testing.T) {
	for _, missed := range []int{1, 2} {
		f := seedNetwork(t, tronFamily)
		node := tronHistory()
		reader := f.tronReader(t, node)
		f.scanThrough(t, tronScanned, nil)
		node.headErr = errors.New("node unavailable")
		if err := f.runTron(t, reader); !errors.Is(err, node.headErr) {
			t.Fatalf("a failed head read = %v, want its error", err)
		}
		f.requireNoCustody(t, f.native)
		node.headErr = nil
		for read := 1; read <= 2; read++ {
			node.tokenErr = nil
			if read == missed {
				node.tokenErr = errors.New("contract call failed")
			}
			if err := f.runTron(t, reader); !errors.Is(err, node.tokenErr) {
				t.Fatalf("read %d of the pair = %v, want %v", read, err, node.tokenErr)
			}
		}
		f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
		f.requireNoCustody(t, f.token)
	}
}

// A read the node serves too slowly for its run stops with a quarter of the run left, reads the head after it and
// keeps what it read: TRX here, the token being read when the stop came left for the next read.
func TestTronKeepsWhatItReadBeforeTheRunEnds(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	f.scanThrough(t, tronScanned, nil)
	node := tronHistory()
	node.tokenHeld = true
	reader := f.tronReader(t, node)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := asRuntime(t, f.db, func(runtime *gorm.DB) error {
		reader.db = runtime
		return reader.Run(ctx)
	}); err != nil {
		t.Fatalf("a read the stop cut = %v, want what it read kept", err)
	}
	f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
	f.requireNoCustody(t, f.token)
	if node.calls != 4 {
		t.Fatalf("the node was asked %d times, want the head, TRX, the token cut and the head after", node.calls)
	}
}

// Heads that go back within a read bracket nothing: the read is discarded, not kept for later.
func TestTronDiscardsAReadWhoseHeadWentBack(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	node := tronHistory()
	node.heads = []int64{102, 100, 100, 102, 125, 126}
	reader := f.tronReader(t, node)
	f.scanThrough(t, tronScanned, nil)
	if err := f.runTron(t, reader); err == nil || !strings.Contains(err.Error(), "moved from 102 to 100") {
		t.Fatalf("a head that went back = %v, want it named", err)
	}
	f.requireNoCustody(t, f.native)
	f.runTronTicks(t, reader, 2)
	f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
}

// A balance the node could not give is no reading, and one below zero is never recorded.
func TestTronRecordsNoBalanceTheNodeCannotGive(t *testing.T) {
	for _, tc := range []struct {
		balance *big.Int
		refused error
	}{{nil, errNoBalance}, {big.NewInt(-1), treasurycustody.ErrInvalidReading}} {
		f := seedNetwork(t, tronFamily)
		node := tronHistory()
		node.token = tc.balance
		f.scanThrough(t, tronScanned, nil)
		reader := f.tronReader(t, node)
		_ = f.runTron(t, reader)
		if err := f.runTron(t, reader); !errors.Is(err, tc.refused) {
			t.Fatalf("token balance %v: the read = %v, want %v", tc.balance, err, tc.refused)
		}
		f.requireNoCustody(t, f.token)
		f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
	}
}

// A free plan's run pays only a few balance reads, so a slower cycle would show the treasury as many times later.
func TestTheCustodyReadersRunEveryMinute(t *testing.T) {
	read := task("custody", nil)
	if read.CycleDelay == nil || *read.CycleDelay != time.Minute || read.Timeout != time.Minute || !read.Optional {
		t.Fatalf("a custody reader's task is %+v, want optional, every minute, for at most a minute", read)
	}
}
