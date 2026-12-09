package evmoutbound

import (
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

const (
	// Far above what the fixture node prices a transfer at.
	roomyFee = "1000000000000000"
	// What the fixture node prices a native transfer at: 25,200 gas at 1.25 gwei.
	nativeTransferFee = 31_500_000_000_000
	// And a token transfer: 43,100 gas, sized for a new holder, at 1.25 gwei.
	tokenTransferFee = 53_875_000_000_000
)

// A native sweep is signed by its deposit key, at the deposit address's first nonce, and holds its fee alone: the
// amount leaves a deposit address, not the ledger.
func TestANativeSweepIsSignedByItsDepositKeyAndHoldsItsFeeAlone(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 7)
	sweepID := f.sweep(t, f.db, source, f.nativeAssetID, "1", roomyFee, nil)
	balance := ether("2")
	node := sweepNode(balance, nil)

	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })

	if state := sweepState(t, f.db, sweepID); state != "broadcast/1/-/1/1/-" {
		t.Fatalf("the sweep is %s, want broadcast on its first attempt, one intent and one hold", state)
	}
	if len(node.sent) != 1 {
		t.Fatalf("sent %d transactions, want 1", len(node.sent))
	}
	signed, sender := decodeSent(t, node.sent[0])
	if sender != common.HexToAddress(source.address) || signed.Nonce() != 0 ||
		*signed.To() != common.HexToAddress(f.treasury) || signed.Value().Cmp(ether("1")) != 0 {
		t.Fatalf("sent %s -> %s value %s at nonce %d, want the deposit's 1 ether to the treasury at 0",
			sender.Hex(), signed.To().Hex(), signed.Value(), signed.Nonce())
	}
	// Signed amount plus signed cap stays within what the source held.
	spend := new(big.Int).Add(signed.Value(), new(big.Int).Mul(new(big.Int).SetUint64(signed.Gas()), signed.GasPrice()))
	if spend.Cmp(balance) > 0 {
		t.Fatalf("the sweep may spend %s of the source's %s", spend, balance)
	}
	var evidence struct {
		Key        string `gorm:"column:signer_key_reference"`
		Allocation string `gorm:"column:address"`
		Purpose    string `gorm:"column:purpose"`
		Held       string `gorm:"column:held"`
		Asset      uuid.UUID
	}
	if err := f.db.Raw(`
		SELECT intent.signer_key_reference, allocation.address, hold.purpose, hold.amount::text AS held,
		       hold.chain_asset_id AS asset
		  FROM signed_transaction_intents AS intent
		  JOIN evm_nonce_allocations AS allocation ON allocation.id = intent.evm_nonce_allocation_id
		  JOIN withdrawal_reservations AS hold ON hold.withdrawal_id = intent.withdrawal_id
		 WHERE intent.withdrawal_id = ?`, sweepID).Scan(&evidence).Error; err != nil {
		t.Fatal(err)
	}
	cap := new(big.Int).Mul(new(big.Int).SetUint64(signed.Gas()), signed.GasPrice())
	if evidence.Key != source.reference() || evidence.Allocation != source.lower() ||
		evidence.Purpose != "network_fee" || evidence.Asset != f.nativeAssetID ||
		testutil.MustParseExactAmount(evidence.Held).String() != mustAtomicEther(t, cap) {
		t.Fatalf("the sweep's evidence is %+v, want its deposit key, its address's lane and its fee %s alone",
			evidence, cap)
	}
}

func mustAtomicEther(t *testing.T, wei *big.Int) string {
	t.Helper()
	return testutil.MustParseExactAmount(new(big.Float).Quo(new(big.Float).SetInt(wei),
		new(big.Float).SetInt(ether("1"))).Text('f', 18)).String()
}

// The treasury instance never takes a sweep, and the sweep instance never takes a payout or a gas top-up.
func TestEachInstanceClaimsOnlyItsOwnKinds(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 3)
	payoutID := createPreparationWithdrawal(t, f.preparationFixture, f.nativeAssetID, "1")
	sweepID := f.sweep(t, f.db, source, f.nativeAssetID, "1", roomyFee, nil)

	f.asSweeper(t, sweepNode(ether("2"), nil), func(worker *Worker) { cycle(t, worker, 2) })
	if state := payoutState(t, f.preparationFixture, payoutID); !strings.HasPrefix(state, "queued/0/") {
		t.Fatalf("the sweep instance moved the payout: %s", state)
	}
	if state := sweepState(t, f.db, sweepID); !strings.HasPrefix(state, "broadcast/1/") {
		t.Fatalf("the sweep instance left its sweep %s", state)
	}
	// The claim itself, past every reading before it: a sweep's claim never takes the queued payout.
	if execution, err := f.store.claim(t.Context(), "evm-kinds", time.Minute, []uuid.UUID{f.blockchainID}, true,
		""); !errors.Is(err, ErrNoWithdrawal) {
		t.Fatalf("a sweep's claim took %+v, %v; want no work", execution, err)
	}

	g := seedSweepFixture(t)
	other := g.source(t, 4)
	queued := g.sweep(t, g.db, other, g.nativeAssetID, "1", roomyFee, nil)
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}
	asRuntime(t, g.preparationFixture, map[uuid.UUID]NodeRPC{g.blockchainID: node}, func(worker *Worker) {
		cycle(t, worker, 2)
	})
	if state := sweepState(t, g.db, queued); state != "queued/0/-/0/0/-" || len(node.sent) != 0 {
		t.Fatalf("the treasury instance moved a sweep: %s, %d sent", state, len(node.sent))
	}
	if execution, err := g.store.ClaimForNetworks(t.Context(), "evm-kinds", time.Minute,
		[]uuid.UUID{g.blockchainID}); !errors.Is(err, ErrNoWithdrawal) {
		t.Fatalf("the treasury's claim took %+v, %v; want no work", execution, err)
	}
}
