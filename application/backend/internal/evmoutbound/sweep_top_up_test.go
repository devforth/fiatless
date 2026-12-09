package evmoutbound

import (
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

// EVM-31: a token sweep waits for the gas top-up it names. While the top-up is queued, signed or confirming, and while
// a reorg case of it is open, the sweep is not claimed; once the treasury's top-up is confirmed it goes out from the
// deposit, paid by the gas the top-up brought. The top-up posts nothing at settlement either.
func TestATokenSweepWaitsForItsGasTopUpToConfirm(t *testing.T) {
	t.Parallel()
	for _, reorged := range []bool{false, true} {
		name := "confirmed"
		if reorged {
			name = "reorged after it confirmed"
		}
		t.Run(name, func(t *testing.T) {
			f := seedSweepFixture(t)
			source := f.source(t, 11)
			topUpID, sweepID := f.toppedUpSweep(t, source, "0.001", "100", roomyFee)
			depositNode := sweepNode(ether("1"), big.NewInt(1_000_000_000))
			sweepOnce := func(want string) {
				t.Helper()
				f.asSweeper(t, depositNode, func(worker *Worker) { cycle(t, worker, 1) })
				if state := sweepState(t, f.db, sweepID); !strings.HasPrefix(state, want) {
					t.Fatalf("the token sweep is %s, want %s", state, want)
				}
			}
			sweepOnce("queued/0/-/0/0/")

			treasuryNode := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
				deposits: map[common.Address]*big.Int{common.HexToAddress(source.address): new(big.Int)}}
			asRuntime(t, f.preparationFixture, map[uuid.UUID]NodeRPC{f.blockchainID: treasuryNode},
				func(worker *Worker) { cycle(t, worker, 1) })
			if state := sweepState(t, f.db, topUpID); state != "broadcast/1/-/1/2/-" || len(treasuryNode.sent) != 1 {
				t.Fatalf("the top-up is %s with %d sent, want it broadcast under its principal and fee", state,
					len(treasuryNode.sent))
			}
			sweepOnce("queued/0/-/0/0/")

			landed := f.land(t, treasuryNode.sent[0], true, true, strings.ToLower(f.treasury), source.lower(),
				f.nativeAssetID, 18)
			if result := f.settle(t); !result.Settled || result.Status != models.WithdrawalStatusConfirmed {
				t.Fatalf("the top-up settled %+v, want confirmed", result)
			}
			if trail := f.ledgerTrail(t, topUpID, landed); trail !=
				"0/network_fee:released:posted_from_chain_effects,principal:released:posted_from_chain_effects/sweep" {
				t.Fatalf("the settled top-up left %s, want no posting and both holds released", trail)
			}
			if reorged {
				// A reorg takes the top-up's block: while its case is open the sweep it paid for waits.
				reverseCanonicalOutbound(t, canonicalSettlementFixture{
					broadcast:   broadcastFixture{db: f.db, store: f.store},
					transaction: models.ChainTransaction{ID: landed, RequiredConfirmationCount: ptr(int64(1))},
				}, "evm-sweep-reorg")
				var open int64
				if err := f.db.Raw(`SELECT count(*) FROM outbound_canonical_reorg_cases
					WHERE withdrawal_id = ? AND status <> 'resolved'`, topUpID).Scan(&open).Error; err != nil || open != 1 {
					t.Fatalf("premise: the reorged top-up has %d open cases (%v), want 1", open, err)
				}
				sweepOnce("queued/0/-/0/0/")
				// Migration 94's rule: the reorged top-up holds no treasury nonce, so payouts go on meanwhile.
				payoutID := createPreparationWithdrawal(t, f.preparationFixture, f.nativeAssetID, "1")
				asRuntime(t, f.preparationFixture, map[uuid.UUID]NodeRPC{f.blockchainID: treasuryNode},
					func(worker *Worker) { cycle(t, worker, 1) })
				if state := payoutState(t, f.preparationFixture, payoutID); !strings.HasPrefix(state, "broadcast/1/") {
					t.Fatalf("a payout behind the reorged top-up is %s, want it sent", state)
				}
				return
			}
			sweepOnce("broadcast/1/-/1/1/-")
			signed, sender := decodeSent(t, depositNode.sent[0])
			if sender != common.HexToAddress(source.address) || *signed.To() != common.HexToAddress(storeContract) ||
				common.BytesToAddress(signed.Data()[4:36]) != common.HexToAddress(f.treasury) ||
				new(big.Int).SetBytes(signed.Data()[36:]).Cmp(big.NewInt(100_000_000)) != 0 {
				t.Fatalf("sent %s's call to %s with %x, want the deposit's 100 tokens to the treasury",
					sender.Hex(), signed.To().Hex(), signed.Data())
			}
		})
	}
}

func ptr[T any](value T) *T { return &value }

// A restored database, or a customer's own native, can leave the deposit already holding what its top-up would bring:
// the top-up's claim reads the deposit at the confirmed block, ends unsent as gas_already_there once the deposit holds
// its sweep's fee cap, and the token sweep waiting on it goes out. Below the cap the top-up is sent.
func TestAGasTopUpWhoseDepositHoldsTheGasEndsUnsentAndItsSweepGoesOn(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		held    *big.Int
		topUp   string
		sweepTo string
	}{
		{"the deposit holds the sweep's fee cap", feeCap(), "failed/1/gas_already_there/0/0/gas_already_there",
			"broadcast/1/-/1/1/-"},
		{"the deposit holds one wei less", new(big.Int).Sub(feeCap(), big.NewInt(1)), "broadcast/1/-/1/2/-",
			"queued/0/-/0/0/-"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := seedSweepFixture(t)
			source := f.source(t, 12)
			topUpID, sweepID := f.toppedUpSweep(t, source, "0.001", "100", roomyFee)
			treasuryNode := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
				deposits: map[common.Address]*big.Int{common.HexToAddress(source.address): test.held}}
			asRuntime(t, f.preparationFixture, map[uuid.UUID]NodeRPC{f.blockchainID: treasuryNode},
				func(worker *Worker) { cycle(t, worker, 1) })
			if state := sweepState(t, f.db, topUpID); state != test.topUp {
				t.Fatalf("the top-up is %s with %d sent, want %s", state, len(treasuryNode.sent), test.topUp)
			}
			depositNode := sweepNode(ether("1"), big.NewInt(1_000_000_000))
			f.asSweeper(t, depositNode, func(worker *Worker) { cycle(t, worker, 1) })
			if state := sweepState(t, f.db, sweepID); state != test.sweepTo {
				t.Fatalf("the token sweep is %s, want %s", state, test.sweepTo)
			}
		})
	}
}

// roomyFee, the fee cap the fixture sweeps sign under.
func feeCap() *big.Int {
	cap, _ := new(big.Int).SetString(roomyFee, 10)
	return cap
}
