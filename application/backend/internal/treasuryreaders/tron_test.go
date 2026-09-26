package treasuryreaders

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Answers SolidifiedHead from a script, one head per call, and the state it holds at the time.
type tronNode struct {
	heads    []int64
	hash     func(int64) string
	native   *big.Int
	staked   *big.Int
	token    *big.Int
	headErr  error
	tokenErr error
	calls    int
}

func (n *tronNode) SolidifiedHead(context.Context) (scan.Head, error) {
	n.calls++
	if n.headErr != nil {
		return scan.Head{}, n.headErr
	}
	position := n.heads[0]
	n.heads = n.heads[1:]
	return scan.Head{Position: uint64(position), Hash: n.hash(position)}, nil
}

func (n *tronNode) Account(_ context.Context, address string) (TronAccount, error) {
	n.calls++
	if address != tronFamily.treasury {
		return TronAccount{}, errors.New("not the treasury")
	}
	return TronAccount{Spendable: n.native, Staked: n.staked}, nil
}

func (n *tronNode) TRC20Balance(_ context.Context, contract, holder string) (*big.Int, error) {
	n.calls++
	if contract != tronFamily.token || holder != tronFamily.treasury {
		return nil, errors.New("not the treasury's token")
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

// One read records nothing; the next tick's agreeing read is kept at its later head, with its stake.
func TestTronRecordsTheSolidifiedStateTheNextReadConfirms(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	f.scanThrough(t, 128, nil)
	node := tronBalances()
	node.staked = big.NewInt(4_100_000_000)
	reader := f.tronReader(t, node)
	f.runTronTicks(t, reader, 1)
	f.requireNoCustody(t, f.native)
	f.requireNoCustody(t, f.token)
	node.staked = big.NewInt(4_000_000_000)
	f.runTronTicks(t, reader, 1)
	f.requireCustody(t, f.native, 126, f.family.hash(126), "5")
	f.requireCustody(t, f.token, 126, f.family.hash(126), "7.25")
	if staked := f.stakedOf(t, f.native); staked != "4000" {
		t.Fatalf("the native stake = %s, want the second read's 4000", staked)
	}
	if staked := f.stakedOf(t, f.token); staked != "NULL" {
		t.Fatalf("a token recorded a stake of %s", staked)
	}
}

// Kept only once the scanner holds the window past the later head; no new read is taken meanwhile.
func TestTronWaitsForTheScannerToHoldTheWindow(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	node := tronBalances()
	node.heads = []int64{100, 102, 125, 126, 150, 151}
	reader := f.tronReader(t, node)
	f.scanThrough(t, 127, nil)
	f.runTronTicks(t, reader, 3)
	if node.calls != 8 {
		t.Fatalf("the node was asked %d times, want only the two reads' 8 while the scanner is short", node.calls)
	}
	f.requireNoCustody(t, f.native)

	// A halted scanner holds nothing it can vouch for.
	f.scanThrough(t, 128, nil)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET halted_at = now(), halt_reason = 'test_halt' WHERE blockchain_id = ?`,
		f.networkID)
	f.runTronTicks(t, reader, 1)
	f.requireNoCustody(t, f.native)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET halted_at = NULL, halt_reason = NULL WHERE blockchain_id = ?`, f.networkID)
	f.runTronTicks(t, reader, 1)
	f.requireCustody(t, f.native, 126, f.family.hash(126), "5")
	if node.calls != 8 {
		t.Fatalf("the node was asked %d times, want the one pair kept", node.calls)
	}
}

// A movement from two blocks before the first read to two after the second could be in the reads or not.
// One above it, like a transfer the node still held pooled, is in no solidified state yet.
func TestTronDropsAReadingAMovementCouldHideIn(t *testing.T) {
	for _, tc := range []struct {
		at   int64
		kept bool
	}{
		{at: 98, kept: true},
		{at: 99, kept: false},
		{at: 113, kept: false},
		{at: 128, kept: false},
		{at: 129, kept: true},
		{at: 150, kept: true},
	} {
		f := seedNetwork(t, tronFamily)
		f.scanThrough(t, 150, nil)
		f.movement(t, tc.at, f.native, tronFamily.treasury, "1")
		f.movement(t, tc.at, f.token, tronFamily.ours, "1")
		f.runTronTicks(t, f.tronReader(t, tronBalances()), 2)
		if tc.kept {
			f.requireCustody(t, f.native, 126, f.family.hash(126), "5")
		} else {
			f.requireNoCustody(t, f.native)
		}
		// Another address's movement hides nothing.
		f.requireCustody(t, f.token, 126, f.family.hash(126), "7.25")
	}
}

// A lagging backend answers the first read as of block 95, before a payout of 1 at 97, under heads 100 and 102.
// The next tick's read disagrees, so both reads are dropped and the tick after starts a new pair.
func TestTronKeepsNoReadingALaggingBackendGave(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	f.scanThrough(t, 178, nil)
	f.movement(t, 97, f.native, tronFamily.treasury, "-1")
	node := tronBalances()
	node.heads = []int64{100, 102, 125, 126, 150, 151, 175, 176}
	reader := f.tronReader(t, node)
	for tick, sun := range []int64{6_000_000, 5_000_000, 5_000_000} {
		node.native = big.NewInt(sun)
		f.runTronTicks(t, reader, 1)
		for _, asset := range []uuid.UUID{f.native, f.token} {
			if row := f.custody(t, asset); row != nil {
				t.Fatalf("tick %d kept %s at %d, from a pair a lagging backend answered", tick+1, row.Balance,
					row.Position)
			}
		}
	}
	f.runTronTicks(t, reader, 1)
	f.requireCustody(t, f.native, 176, f.family.hash(176), "5")
}

// A second read whose heads come before the first's does not follow it; a backend behind the rest answered it.
func TestTronKeepsAPairOnlyWhenTheSecondReadFollowsTheFirst(t *testing.T) {
	for _, tc := range []struct {
		secondFrom int64
		kept       bool
	}{{101, false}, {102, true}} {
		f := seedNetwork(t, tronFamily)
		f.scanThrough(t, 128, nil)
		node := tronBalances()
		node.heads = []int64{100, 102, tc.secondFrom, 126}
		f.runTronTicks(t, f.tronReader(t, node), 2)
		if tc.kept {
			f.requireCustody(t, f.native, 126, f.family.hash(126), "5")
		} else {
			f.requireNoCustody(t, f.native)
			f.requireNoCustody(t, f.token)
		}
	}
}

// Every head must be the scanner's canonical block, or the node read another chain, which is said.
func TestTronDropsAReadingOffTheCanonicalChain(t *testing.T) {
	for _, forked := range []int64{100, 102, 125, 126} {
		f := seedNetwork(t, tronFamily)
		node := tronBalances()
		node.hash = func(position int64) string {
			if position == forked {
				return f.family.hash(position + 1_000_000)
			}
			return f.family.hash(position)
		}
		f.scanThrough(t, 128, nil)
		reader := f.tronReader(t, node)
		f.runTronTicks(t, reader, 1)
		want := fmt.Sprintf("block %d (%s) is not the scanner's canonical block", forked, node.hash(forked))
		if err := f.runTron(t, reader); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("a reading off the canonical chain at %d = %v, want it named", forked, err)
		}
		f.requireNoCustody(t, f.native)
		f.requireNoCustody(t, f.token)
	}
}

// A failed read records nothing and the next tick reads again; an asset either read of the pair missed is not kept.
func TestTronRecordsNothingANodeFailedToRead(t *testing.T) {
	for _, missed := range []int{1, 2} {
		f := seedNetwork(t, tronFamily)
		node := tronBalances()
		reader := f.tronReader(t, node)
		f.scanThrough(t, 128, nil)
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
		f.requireCustody(t, f.native, 126, f.family.hash(126), "5")
		f.requireNoCustody(t, f.token)
	}
}

// Heads that go back within a read bracket nothing: the read is discarded, not kept for later.
func TestTronDiscardsAReadWhoseHeadWentBack(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	node := tronBalances()
	node.heads = []int64{102, 100, 100, 102, 125, 126}
	reader := f.tronReader(t, node)
	f.scanThrough(t, 128, nil)
	if err := f.runTron(t, reader); err == nil || !strings.Contains(err.Error(), "moved from 102 to 100") {
		t.Fatalf("a head that went back = %v, want it named", err)
	}
	f.requireNoCustody(t, f.native)
	f.runTronTicks(t, reader, 2)
	f.requireCustody(t, f.native, 126, f.family.hash(126), "5")
}

// A balance the node could not give is no reading, and one below zero is never recorded.
func TestTronRecordsNoBalanceTheNodeCannotGive(t *testing.T) {
	for _, tc := range []struct {
		balance *big.Int
		refused error
	}{{nil, errNoBalance}, {big.NewInt(-1), treasurycustody.ErrInvalidReading}} {
		f := seedNetwork(t, tronFamily)
		node := tronBalances()
		node.token = tc.balance
		f.scanThrough(t, 128, nil)
		reader := f.tronReader(t, node)
		_ = f.runTron(t, reader)
		if err := f.runTron(t, reader); !errors.Is(err, tc.refused) {
			t.Fatalf("token balance %v: the read = %v, want %v", tc.balance, err, tc.refused)
		}
		f.requireNoCustody(t, f.token)
		f.requireCustody(t, f.native, 126, f.family.hash(126), "5")
	}
}
