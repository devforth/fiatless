package treasuryreaders

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// Answers every asset of the treasury at a head of 100, but only perRun balance reads a run: the next waits for its
// run to end, as a read on a spent share of a plan's credits does. TRX names no block, as on a plan that refuses
// getaccountbalance.
type cutTronNode struct {
	perRun, served int
}

func (n *cutTronNode) SolidifiedHead(ctx context.Context) (scan.Head, error) {
	return scan.Head{Position: 100, Hash: tronFamily.hash(100)}, ctx.Err()
}

func (n *cutTronNode) balance(ctx context.Context) error {
	if n.served == n.perRun {
		<-ctx.Done()
		return ctx.Err()
	}
	n.served++
	return nil
}

func (n *cutTronNode) Account(ctx context.Context, _ string, _ scan.Head) (TronAccount, error) {
	if err := n.balance(ctx); err != nil {
		return TronAccount{}, err
	}
	return TronAccount{Spendable: big.NewInt(5_000_000), Staked: new(big.Int), Unbound: errors.New("no history")}, nil
}

func (n *cutTronNode) TRC20Balance(ctx context.Context, _, _ string) (*big.Int, error) {
	return big.NewInt(7_250_000), n.balance(ctx)
}

// The treasury's custody readings.
func (f *fixture) kept(t *testing.T) (kept int) {
	t.Helper()
	if err := f.db.Raw(`SELECT count(*) FROM treasury_custody WHERE blockchain_id = ?`, f.networkID).Row().
		Scan(&kept); err != nil {
		t.Fatal(err)
	}
	return kept
}

// TRX and seven tokens, three reads a run: each pair starts with the assets paired longest ago, so the three pairs that
// cover the treasury keep every asset in six runs. Read in a fixed order, every pair read TRX and the same two tokens.
func TestTronResumesWhereTheLastPairStopped(t *testing.T) {
	f := seedNetwork(t, tronFamily)
	f.scanThrough(t, 100+TronBackendLagBlocks, nil)
	for index := range 6 {
		f.addToken(t, fmt.Sprintf(`{"contract_address":"TResumeToken%d"}`, index), "active")
	}
	const assets, perRun = 8, 3
	node := &cutTronNode{perRun: perRun}
	reader, err := NewTron(testutil.RuntimeRoleDB(t, f.db), f.networkID, node)
	if err != nil {
		t.Fatal(err)
	}
	runs := 0
	for ; runs < 12 && f.kept(t) < assets; runs++ {
		node.served = 0
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := reader.Run(ctx)
		cancel()
		if err != nil && !errors.Is(err, ErrTRXCustodyFallback) {
			t.Fatalf("run %d: %v", runs+1, err)
		}
	}
	if kept := f.kept(t); kept != assets || runs != 2*((assets+perRun-1)/perRun) {
		t.Fatalf("after %d runs %d of %d assets kept; want every one in %d", runs, kept, assets,
			2*((assets+perRun-1)/perRun))
	}
	for _, asset := range []uuid.UUID{f.native, f.token} {
		if row := f.custody(t, asset); row == nil || row.Position != 100 {
			t.Fatalf("asset %s kept %+v, want at the later head 100", asset, row)
		}
	}
}
