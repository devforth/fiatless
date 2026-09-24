package treasuryreaders

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"

	"gorm.io/gorm"
)

// Answers Heads from a script, one head per call, and the balances it holds at the time.
type tronNode struct {
	heads    []int64
	hash     func(int64) string
	native   *big.Int
	token    *big.Int
	headErr  error
	tokenErr error
	calls    int
}

func (n *tronNode) Heads(context.Context) (scan.Heads, error) {
	n.calls++
	if n.headErr != nil {
		return scan.Heads{}, n.headErr
	}
	position := n.heads[0]
	n.heads = n.heads[1:]
	return scan.Heads{Observed: scan.Head{Position: uint64(position), Hash: n.hash(position)}}, nil
}

func (n *tronNode) AccountBalanceAtHead(_ context.Context, address string) (*big.Int, error) {
	n.calls++
	if address != tronFamily.treasury {
		return nil, errors.New("not the treasury")
	}
	return n.native, nil
}

func (n *tronNode) TRC20BalanceAtHead(_ context.Context, contract, holder string) (*big.Int, error) {
	n.calls++
	if contract != tronFamily.token || holder != tronFamily.treasury {
		return nil, errors.New("not the treasury's token")
	}
	return n.token, n.tokenErr
}

// Reads at heads 100..102, then again at from..from+1 once the scanner holds covered.
func (f *fixture) tronTicks(t *testing.T, node *tronNode, covered, from int64) (*Tron, error) {
	t.Helper()
	reader := f.tronReader(t, node, from)
	if err := f.runTron(t, reader); err != nil {
		t.Fatalf("first read: %v", err)
	}
	f.scanThrough(t, covered, nil)
	return reader, f.runTron(t, reader)
}

func (f *fixture) tronReader(t *testing.T, node *tronNode, from int64) *Tron {
	t.Helper()
	if node.hash == nil {
		node.hash = f.family.hash
	}
	node.heads = []int64{100, 102, from, from + 1}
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
	return &tronNode{native: big.NewInt(5_000_000), token: big.NewInt(7_250_000)}
}

func TestTronKeepsAHeadReadingOnceItsBlocksSettle(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	node := tronBalances()
	if _, err := f.tronTicks(t, node, 122, 125); err != nil {
		t.Fatalf("second read: %v", err)
	}
	f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
	f.requireCustody(t, f.token, 102, f.family.hash(102), "7.25")
}

func TestTronWaitsForTheScannerToHoldTheSettleBlocks(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	node := tronBalances()
	reader, err := f.tronTicks(t, node, 121, 125)
	if err != nil {
		t.Fatalf("second tick: %v", err)
	}
	if node.calls != 4 {
		t.Fatalf("the node was asked %d times, want only the first read's 4 while the scanner is short", node.calls)
	}
	f.requireNoCustody(t, f.native)

	// A halted scanner holds nothing it can vouch for.
	f.scanThrough(t, 122, nil)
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
}

// Only a movement after the first head and through the settle blocks can hide in the reading.
func TestTronDropsAReadingAMovementCouldHideIn(t *testing.T) {
	for _, tc := range []struct {
		at   int64
		kept bool
	}{
		{at: 100, kept: true},
		{at: 101, kept: false},
		{at: 122, kept: false},
		{at: 123, kept: true},
	} {
		f := seedNetwork(t, tronFamily)
		f.scanThrough(t, 123, nil)
		f.movement(t, tc.at, f.native, tronFamily.treasury, "1")
		f.movement(t, tc.at, f.token, "TLyqzVGLV1srkB7dToTAEqgDSfPtXRJZYH", "1")
		if _, err := f.tronTicks(t, tronBalances(), 123, 125); err != nil {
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

// A pooled transaction the node counted and then dropped leaves the next read disagreeing.
func TestTronDropsAReadingTheNextReadDisagreesWith(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	node := tronBalances()
	reader := f.tronReader(t, node, 125)
	if err := f.runTron(t, reader); err != nil {
		t.Fatal(err)
	}
	node.native = big.NewInt(4_000_000)
	f.scanThrough(t, 122, nil)
	if err := f.runTron(t, reader); err != nil {
		t.Fatal(err)
	}
	f.requireNoCustody(t, f.native)
	f.requireCustody(t, f.token, 102, f.family.hash(102), "7.25")
}

// The second read must come from past the settle blocks: a lagging node's head cannot vouch for them.
func TestTronDropsAReadingWhoseNextReadIsTooEarly(t *testing.T) {
	for _, tc := range []struct {
		from int64
		kept bool
	}{{from: 121, kept: false}, {from: 122, kept: true}} {
		f := seedNetwork(t, tronFamily)
		if _, err := f.tronTicks(t, tronBalances(), 122, tc.from); err != nil {
			t.Fatal(err)
		}
		if tc.kept {
			f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
		} else {
			f.requireNoCustody(t, f.native)
		}
	}
}

// Both heads must be the scanner's canonical blocks, or the node read another chain.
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
		if _, err := f.tronTicks(t, node, 122, 125); err != nil {
			t.Fatal(err)
		}
		f.requireNoCustody(t, f.native)
		f.requireNoCustody(t, f.token)
	}
}

// A failed read records nothing and keeps the earlier reading waiting for a read that works.
func TestTronRecordsNothingANodeFailedToRead(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	node := tronBalances()
	reader := f.tronReader(t, node, 125)
	if err := f.runTron(t, reader); err != nil {
		t.Fatal(err)
	}
	f.scanThrough(t, 122, nil)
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
	reader := f.tronReader(t, node, 125)
	node.heads = append([]int64{102, 100}, node.heads...)
	if err := f.runTron(t, reader); err == nil || !strings.Contains(err.Error(), "moved from 102 to 100") {
		t.Fatalf("a head that went back = %v, want it named", err)
	}
	if err := f.runTron(t, reader); err != nil {
		t.Fatal(err)
	}
	f.scanThrough(t, 122, nil)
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
		reader := f.tronReader(t, node, 125)
		first := f.runTron(t, reader)
		f.scanThrough(t, 122, nil)
		if err := errors.Join(first, f.runTron(t, reader)); !errors.Is(err, tc.refused) {
			t.Fatalf("token balance %v: the reads = %v, want %v", tc.balance, err, tc.refused)
		}
		f.requireNoCustody(t, f.token)
		f.requireCustody(t, f.native, 102, f.family.hash(102), "5")
	}
}
