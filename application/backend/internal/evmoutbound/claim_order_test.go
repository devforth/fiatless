package evmoutbound

import (
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

// Payouts that no try can send are due again before the lane has tried them all: a claim every 10 seconds, a retry after
// 15. A gas top-up, here another network's, still gets its turn once each was tried.
func TestPayoutsNoTryCanSendLeaveATurnForAGasTopUp(t *testing.T) {
	t.Parallel()
	for name, stuck := range map[string]struct {
		node fakeOutboundNode
		code string
	}{
		// ETH to an address Sepolia has never seen: 248,870 gas at 36 gwei is past the default 0.005 ETH.
		"over a fee limit": {fakeOutboundNode{gasPrice: big.NewInt(30_000_000_000), gasLimit: 207_391},
			outbound.FeeAboveLimitCode},
		"an estimate that halts without a revert": {fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
			estimateErr: rpcAnswer{-32003, "EVM error: InvalidJump"}}, "rpc_estimate_failed"},
	} {
		for _, payouts := range []int{2, 3} {
			t.Run(fmt.Sprintf("%d payouts, %s", payouts, name), func(t *testing.T) {
				t.Parallel()
				f := seedSweepFixture(t)
				source := f.source(t, 12)
				topUp, _ := f.toppedUpSweep(t, source, "0.001", "100", roomyFee)
				other := seedPreparationNetwork(t, f.db, "11155111")
				fundPreparationAccount(t, other, other.nativeAssetID, "5")
				queue := []uuid.UUID{topUp}
				for range payouts {
					queue = append(queue, createPreparationWithdrawal(t, other, other.nativeAssetID, "0.1"))
				}
				node := stuck.node
				asRuntime(t, f.preparationFixture, map[uuid.UUID]NodeRPC{other.blockchainID: &node,
					f.blockchainID: &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
						deposits: map[common.Address]*big.Int{common.HexToAddress(source.address): new(big.Int)}},
				}, func(worker *Worker) {
					network := worker.networks[other.blockchainID]
					network.Policy, _ = DefaultPolicy(11155111)
					worker.networks[other.blockchainID], worker.retryDelay = network, 15*time.Second
					for range payouts + 1 {
						cycle(t, worker, 1)
						becomes(t, f.db, `next_attempt_at = next_attempt_at - interval '10 seconds',
							last_attempt_at = last_attempt_at - interval '10 seconds'`, queue...)
					}
				})
				if state := sweepState(t, f.db, topUp); !strings.HasPrefix(state, "broadcast/1/") {
					t.Fatalf("after %d turns the top-up is %s, want it sent", payouts+1, state)
				}
				for _, payout := range queue[1:] {
					if state := payoutState(t, other, payout); state != "queued/0/"+stuck.code+"/0/0" {
						t.Fatalf("a stuck payout is %s, want queued/0/%s/0/0", state, stuck.code)
					}
				}
			})
		}
	}
}

// A payout handed back once lets fresh ones by for 10 minutes and no longer: then it goes first, however many come.
func TestAPayoutHandedBackGoesBeforeFreshOnesAfterTenMinutes(t *testing.T) {
	t.Parallel()
	for name, node := range map[string]*fakeOutboundNode{
		"an estimate the node did not answer": {gasPrice: big.NewInt(1_000_000_000), estimateErr: errUpstreamTimeout},
		"a price over a fee limit":            {gasPrice: big.NewInt(500_000_000_000)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := seedPreparationFixture(t)
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "100")
			handedBack := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1")
			worker := nativeWorker(t, fixture, node)
			cycle(t, worker, 1)
			if state := payoutState(t, fixture, handedBack); !strings.HasPrefix(state, "queued/0/") ||
				strings.HasPrefix(state, "queued/0/-/") {
				t.Fatalf("premise: the payout is %s, want it handed back unspent", state)
			}
			node.gasPrice, node.estimateErr = big.NewInt(1_000_000_000), nil
			twoMinutesOn := `next_attempt_at = next_attempt_at - interval '2 minutes',
				last_attempt_at = last_attempt_at - interval '2 minutes'`
			for minutes := 2; minutes < 10; minutes += 2 {
				becomes(t, fixture.db, twoMinutesOn, handedBack)
				fresh := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1")
				execution, err := fixture.store.claimAllNetworks(t.Context(), "claim-order-test", time.Minute)
				if err != nil || execution.Lease.WithdrawalID != fresh {
					t.Fatalf("%d minutes on the lane claimed %+v (%v), want the fresh payout", minutes, execution, err)
				}
				if err := fixture.store.FailPreBroadcast(t.Context(), execution.Lease, "test_over", "test"); err != nil {
					t.Fatal(err)
				}
			}
			becomes(t, fixture.db, twoMinutesOn, handedBack)
			fresh := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1")
			cycle(t, worker, 1)
			if state := payoutState(t, fixture, handedBack); !strings.HasPrefix(state, "broadcast/1/") {
				t.Fatalf("after its 10 minutes the payout is %s and the fresh one %s, want it sent first", state,
					payoutState(t, fixture, fresh))
			}
		})
	}
}

// Only a try of its own costs a payout its place before the gas top-ups, for 10 minutes and never behind a later one:
// so one top-up at most, which holds the lane past them, goes before the payouts a fee spike handed back.
func TestAPayoutKeepsItsPlaceBeforeTheGasTopUps(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		payout  string
		drifted bool
		first   bool
	}{
		"held back by a nonce drift, never tried": {drifted: true, first: true},
		"tried 11 minutes ago, due after it": {first: true, payout: `next_attempt_at = clock_timestamp() - interval '1 minute',
			last_attempt_at = clock_timestamp() - interval '11 minutes'`},
		"tried 9 minutes ago, due after it": {payout: `next_attempt_at = clock_timestamp() - interval '1 minute',
			last_attempt_at = clock_timestamp() - interval '9 minutes'`},
		"tried just now, due before it": {first: true, payout: `next_attempt_at = clock_timestamp() - interval '3 minutes',
			last_attempt_at = clock_timestamp()`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := seedSweepFixture(t)
			topUp, _ := f.toppedUpSweep(t, f.source(t, 12), "0.001", "100", roomyFee)
			payout := createPreparationWithdrawal(t, f.preparationFixture, f.nativeAssetID, "1")
			if test.payout != "" {
				becomes(t, f.db, test.payout, payout)
			}
			if test.drifted {
				states, err := f.store.treasuryNonceStates(t.Context(), []uuid.UUID{f.blockchainID}, testReorgDepth)
				if err != nil || len(states) != 1 {
					t.Fatalf("premise: the treasury's nonce state is %+v, %v", states, err)
				}
				if err := f.store.recordNonceDrift(t.Context(), states[0], 7); err != nil {
					t.Fatal(err)
				}
				if state := payoutState(t, f.preparationFixture, payout); state != "queued/0/treasury_nonce_drift/0/0" {
					t.Fatalf("premise: the payout is %s, want it named by the drift", state)
				}
				if err := f.store.clearNonceDrift(t.Context(), states[0], true); err != nil {
					t.Fatal(err)
				}
			}
			want := topUp
			if test.first {
				want = payout
			}
			execution, err := f.store.claimAllNetworks(t.Context(), "claim-order-test", time.Minute)
			if err != nil || execution.Lease.WithdrawalID != want {
				t.Fatalf("claimed %+v (%v), want %s; the payout goes first: %t", execution, err, want, test.first)
			}
		})
	}
}

// The deposit addresses' lanes have no top-ups to let by: a sweep handed back keeps its place, as dueSweeps reads it.
func TestASweepHandedBackKeepsItsPlace(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	older := f.sweep(t, f.db, f.source(t, 12), f.nativeAssetID, "1", roomyFee, nil)
	f.sweep(t, f.db, f.source(t, 13), f.nativeAssetID, "1", roomyFee, nil)
	becomes(t, f.db, `next_attempt_at = clock_timestamp() - interval '3 minutes', last_attempt_at = clock_timestamp()`, older)
	execution, err := f.store.claim(t.Context(), "claim-order-test", time.Minute, []uuid.UUID{f.blockchainID}, true, "")
	if err != nil || execution.Lease.WithdrawalID != older {
		t.Fatalf("claimed %+v (%v), want the older sweep %s", execution, err, older)
	}
}
