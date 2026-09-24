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

func TestTronRecordsTheSolidifiedStateAtItsLaterHead(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	f.scanThrough(t, 104, nil)
	if err := f.runTron(t, f.tronReader(t, tronBalances())); err != nil {
		t.Fatal(err)
	}
	f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
	f.requireCustody(t, f.token, 102, f.family.hash(102), "7.25")
	if staked := f.stakedOf(t, f.native); staked != "4000" {
		t.Fatalf("the native stake = %s, want 4000", staked)
	}
	if staked := f.stakedOf(t, f.token); staked != "NULL" {
		t.Fatalf("a token recorded a stake of %s", staked)
	}
}

// Kept only once the scanner holds the window past the later head; no new read is taken meanwhile.
func TestTronWaitsForTheScannerToHoldTheWindow(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	node := tronBalances()
	reader := f.tronReader(t, node)
	f.scanThrough(t, 103, nil)
	for range 2 {
		if err := f.runTron(t, reader); err != nil {
			t.Fatal(err)
		}
	}
	if node.calls != 4 {
		t.Fatalf("the node was asked %d times, want only the first read's 4 while the scanner is short", node.calls)
	}
	f.requireNoCustody(t, f.native)

	// A halted scanner holds nothing it can vouch for.
	f.scanThrough(t, 104, nil)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET halted_at = now(), halt_reason = 'test_halt' WHERE blockchain_id = ?`,
		f.networkID)
	if err := f.runTron(t, reader); err != nil {
		t.Fatal(err)
	}
	f.requireNoCustody(t, f.native)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET halted_at = NULL, halt_reason = NULL WHERE blockchain_id = ?`, f.networkID)
	if err := f.runTron(t, reader); err != nil {
		t.Fatal(err)
	}
	f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
	if node.calls != 4 {
		t.Fatalf("the node was asked %d times, want the one read kept", node.calls)
	}
}

// A movement inside the window, two blocks either side of the heads, could be in the reading or not.
// One above it, like a transfer the node still held pooled at the read, is in no solidified state yet.
func TestTronDropsAReadingAMovementCouldHideIn(t *testing.T) {
	for _, tc := range []struct {
		at   int64
		kept bool
	}{
		{at: 98, kept: true},
		{at: 99, kept: false},
		{at: 104, kept: false},
		{at: 105, kept: true},
		{at: 123, kept: true},
	} {
		f := seedNetwork(t, tronFamily)
		f.scanThrough(t, 123, nil)
		f.movement(t, tc.at, f.native, tronFamily.treasury, "1")
		f.movement(t, tc.at, f.token, tronFamily.ours, "1")
		if err := f.runTron(t, f.tronReader(t, tronBalances())); err != nil {
			t.Fatal(err)
		}
		if tc.kept {
			f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
		} else {
			f.requireNoCustody(t, f.native)
		}
		// Another address's movement hides nothing.
		f.requireCustody(t, f.token, 102, f.family.hash(102), "7.25")
	}
}

// Both heads must be the scanner's canonical blocks, or the node read another chain, which is said.
func TestTronDropsAReadingOffTheCanonicalChain(t *testing.T) {
	for _, forked := range []int64{100, 102} {
		f := seedNetwork(t, tronFamily)
		node := tronBalances()
		node.hash = func(position int64) string {
			if position == forked {
				return f.family.hash(position + 1_000_000)
			}
			return f.family.hash(position)
		}
		f.scanThrough(t, 104, nil)
		want := fmt.Sprintf("block %d (%s) is not the scanner's canonical block", forked, node.hash(forked))
		if err := f.runTron(t, f.tronReader(t, node)); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("a reading off the canonical chain at %d = %v, want it named", forked, err)
		}
		f.requireNoCustody(t, f.native)
		f.requireNoCustody(t, f.token)
	}
}

// A failed read records nothing, and the next tick reads again.
func TestTronRecordsNothingANodeFailedToRead(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	node := tronBalances()
	reader := f.tronReader(t, node)
	f.scanThrough(t, 104, nil)
	node.headErr = errors.New("node unavailable")
	if err := f.runTron(t, reader); !errors.Is(err, node.headErr) {
		t.Fatalf("a failed head read = %v, want its error", err)
	}
	f.requireNoCustody(t, f.native)

	node.headErr, node.tokenErr = nil, errors.New("contract call failed")
	if err := f.runTron(t, reader); !errors.Is(err, node.tokenErr) {
		t.Fatalf("a failed token read = %v, want its error", err)
	}
	f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
	f.requireNoCustody(t, f.token)
}

// Heads that go back between the reads bracket nothing: the read is discarded, not kept for later.
func TestTronDiscardsAReadWhoseHeadWentBack(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	node := tronBalances()
	node.heads = []int64{102, 100, 100, 102}
	reader := f.tronReader(t, node)
	f.scanThrough(t, 104, nil)
	if err := f.runTron(t, reader); err == nil || !strings.Contains(err.Error(), "moved from 102 to 100") {
		t.Fatalf("a head that went back = %v, want it named", err)
	}
	f.requireNoCustody(t, f.native)
	if err := f.runTron(t, reader); err != nil {
		t.Fatal(err)
	}
	f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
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
		f.scanThrough(t, 104, nil)
		if err := f.runTron(t, f.tronReader(t, node)); !errors.Is(err, tc.refused) {
			t.Fatalf("token balance %v: the read = %v, want %v", tc.balance, err, tc.refused)
		}
		f.requireNoCustody(t, f.token)
		f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
	}
}
