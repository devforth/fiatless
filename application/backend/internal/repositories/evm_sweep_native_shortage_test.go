package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/sqlfrag"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Answers what an EVM reserve tick asks: the chain, the wallet's balance and a fee quote.
type reservingSweepNode struct {
	unobservableSweepNode
	planning *fakeNativePlanningNode
	balance  *big.Int
}

func (node *reservingSweepNode) ChainID(ctx context.Context) (*big.Int, error) {
	return node.planning.ChainID(ctx)
}

func (node *reservingSweepNode) BalanceAtCanonicalHash(context.Context, common.Address, common.Hash) (*big.Int, error) {
	return new(big.Int).Set(node.balance), nil
}

func (node *reservingSweepNode) CanonicalHeaderAtHash(ctx context.Context, hash common.Hash, position int64) (int64, *big.Int, error) {
	return node.planning.CanonicalHeaderAtHash(ctx, hash, position)
}

func (node *reservingSweepNode) CodeAtCanonicalHash(ctx context.Context, account common.Address, hash common.Hash) ([]byte, error) {
	return node.planning.CodeAtCanonicalHash(ctx, account, hash)
}

func (node *reservingSweepNode) EstimateGasAtCanonicalHash(ctx context.Context, call ethereum.CallMsg, hash common.Hash) (uint64, error) {
	return node.planning.EstimateGasAtCanonicalHash(ctx, call, hash)
}

func (node *reservingSweepNode) SuggestGasPrice(ctx context.Context) (*big.Int, error) {
	return node.planning.SuggestGasPrice(ctx)
}

func (node *reservingSweepNode) SuggestGasTipCap(ctx context.Context) (*big.Int, error) {
	return node.planning.SuggestGasTipCap(ctx)
}

// The gauge's own query, read as the runtime role the scrape uses.
func sweepsWaitingForNativeFunds(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) float64 {
	t.Helper()
	var waiting float64
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		var rows []struct {
			NetworkID string  `gorm:"column:network_id"`
			Items     float64 `gorm:"column:items"`
		}
		if err := runtime.Raw(sqlfrag.SweepsWaitingForNativeFunds).Scan(&rows).Error; err != nil {
			t.Fatalf("read the native-funds gauge: %v", err)
		}
		for _, row := range rows {
			if row.NetworkID == blockchainID.String() {
				waiting = row.Items
			}
		}
	})
	return waiting
}

// EVM charges a reservation's failures, but a project short of native fails every wallet alike: no attempt, no
// second plan while short, and the next tick after funding reserves.
func TestAnEVMSweepTheProjectCannotHoldSpendsNoAttemptAndWaits(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	account := createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.NativeAssetID)
	node := &reservingSweepNode{
		planning: &fakeNativePlanningNode{
			chainID: big.NewInt(8453), header: &types.Header{Number: big.NewInt(fixture.block.Position)},
			gasEstimate: 21_000, gasPrice: big.NewInt(2),
		},
		balance: big.NewInt(1_000_000_000_000_000_000),
	}
	worker := newSweepWorkerOverNode(t, fixture.db, fixture.asset, node, &preparationResolver{})
	ctx := context.Background()

	if err := worker.ReserveNext(ctx); !errors.Is(err, evmoutbound.ErrInsufficientBalance) {
		t.Fatalf("a reservation the empty project cannot hold returned %v, want %v", err, evmoutbound.ErrInsufficientBalance)
	}
	var item struct {
		Status       string `gorm:"column:status"`
		AttemptCount int    `gorm:"column:attempt_count"`
	}
	if err := fixture.db.Raw(`SELECT status, attempt_count FROM evm_sweep_items WHERE id = ?`, fixture.item.ID).
		Scan(&item).Error; err != nil {
		t.Fatal(err)
	}
	if item.Status != "queued" || item.AttemptCount != 0 {
		t.Fatalf("the refused sweep is %s with %d attempts, want queued with none", item.Status, item.AttemptCount)
	}
	if rows := sweepScalar(t, fixture.db, `SELECT count(*) FROM lane_item_quarantine`); rows != 0 {
		t.Fatalf("the shortage counts toward setting the wallet aside: %d rows", rows)
	}
	if waiting := sweepsWaitingForNativeFunds(t, fixture.db, fixture.asset.BlockchainID); waiting != 1 {
		t.Fatalf("fiatless_sweeps_waiting_for_native_funds reads %v, want 1", waiting)
	}

	estimates := node.planning.estimateCalls
	if err := worker.ReserveNext(ctx); err != nil {
		t.Fatalf("the next tick while short returned %v, want no work", err)
	}
	if node.planning.estimateCalls != estimates {
		t.Fatal("the sweep was planned again while the project still could not hold its fee")
	}

	creditOutboundAccount(t, fixture.db, account, testutil.MustParseExactAmount("1"))
	if err := worker.ReserveNext(ctx); err != nil {
		t.Fatalf("the first tick after funding: %v", err)
	}
	assertSweepReservationCount(t, fixture, 1)
	if waiting := sweepsWaitingForNativeFunds(t, fixture.db, fixture.asset.BlockchainID); waiting != 0 {
		t.Fatalf("fiatless_sweeps_waiting_for_native_funds reads %v once funded, want 0", waiting)
	}
}
