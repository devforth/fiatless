package evmsweep

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/tronoutbound"

	"github.com/google/uuid"
)

// Answers the transfer into the treasury as a holder's and into any other address as a new holder's.
type newHolderEnergyNode struct {
	*tronLedgerNode
	treasury          []byte
	holder, newHolder int64
	newHolderErr      error
	newHolderAsked    [][]byte
}

func (n *newHolderEnergyNode) EstimateEnergyAtHead(_ context.Context, _, _ string, data []byte) (int64, error) {
	if bytes.Equal(data[16:36], n.treasury) {
		return n.holder, nil
	}
	n.newHolderAsked = append(n.newHolderAsked, bytes.Clone(data))
	return n.newHolder, n.newHolderErr
}

// A payout can empty the treasury before a token leg lands, and USDT then charges the leg a new holder's energy: a
// fee limit priced for a holder runs out of energy and burns.
func TestATronTokenLegIsPricedForATreasuryThatHoldsNone(t *testing.T) {
	transport := &TronSweepRPCError{cause: errors.New("unavailable")}
	for _, test := range []struct {
		name         string
		newHolderErr error
		wantEnergy   int64
	}{
		// Mainnet USDT, measured 2026-10-13: 64,285 energy into a holder, 130,285 into a new one.
		{name: "a new holder's energy", wantEnergy: 130_285},
		// 64,285 and a write from zero, 15,000 at the highest factor here (3x): not the 130,285 the refusal came with.
		{name: "a token that refuses a new holder keeps the treasury's estimate and a write from zero",
			newHolderErr: fmt.Errorf("%w: REVERT opcode executed", tronoutbound.ErrTransferRefused), wantEnergy: 109_285},
		{name: "an unanswered estimate plans nothing", newHolderErr: transport},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newTronTRC20SweepFixture(t)
			f.node.prices.EnergyMaxFactor = 20_000
			want, err := tronTRC20TransferCalldataFor(f.treasury.Address(), big.NewInt(100_000_000))
			if err != nil {
				t.Fatal(err)
			}
			node := &newHolderEnergyNode{tronLedgerNode: f.node, treasury: want[16:36], holder: 64_285,
				newHolder: 130_285, newHolderErr: test.newHolderErr}
			f.worker.planning.node = node
			// Holds the TRX its fee needs, so the plan is the token transfer alone.
			f.creditDeposit(t, f.nativeAsset, "60")
			f.node.trx[f.deposit.Address()] = big.NewInt(60_000_000)
			ctx := context.Background()
			if err := f.worker.QueueSessions(ctx); err != nil {
				t.Fatalf("queue sessions: %v", err)
			}
			for planned := 0; planned < 2; planned++ {
				lease, err := f.store.ClaimPlanningForNetworks(ctx, "tron-planner", time.Minute, []uuid.UUID{f.blockchainID})
				if err != nil || lease == nil {
					t.Fatalf("claim planning round %d: lease=%v err=%v", planned, lease, err)
				}
				if _, err := f.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
					t.Fatalf("advance planning round %d: %v", planned, err)
				}
			}
			err = f.worker.ReserveNext(ctx)
			if len(node.newHolderAsked) != 1 {
				t.Fatalf("new holder estimates = %d, want 1", len(node.newHolderAsked))
			}
			asked := node.newHolderAsked[0]
			if len(asked) != 68 || !bytes.Equal(asked[:16], want[:16]) || !bytes.Equal(asked[36:], want[36:]) ||
				bytes.Contains(asked[16:36], []byte{0}) {
				t.Fatalf("new holder estimate = %x, want %x into a fresh address", asked, want)
			}
			legs := f.scalar(t, `SELECT count(*) FROM evm_sweep_erc20_plan_legs WHERE blockchain_id = ?`, f.blockchainID)
			if test.wantEnergy == 0 {
				var rpcErr *TronSweepRPCError
				if !errors.As(err, &rpcErr) || legs != 0 {
					t.Fatalf("err = %v with %d legs, want the node's failure and no plan", err, legs)
				}
				return
			}
			if err != nil || legs != 1 {
				t.Fatalf("reserve = %v with %d legs, want the token transfer alone", err, legs)
			}
			ceiling := f.sun(t, `SELECT (maximum_fee_atomic / 1000000)::text FROM evm_sweep_erc20_plan_legs
				WHERE blockchain_id = ?`, f.blockchainID)
			if wantCeiling := test.wantEnergy*420 + 400*1000; ceiling != wantCeiling {
				t.Fatalf("leg ceiling %d sun, want %d energy at 420 sun and 400 bytes at 1000", ceiling, test.wantEnergy)
			}
		})
	}
}
