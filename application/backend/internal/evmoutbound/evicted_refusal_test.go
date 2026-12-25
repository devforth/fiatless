package evmoutbound

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

// The node's JSON-RPC answer to eth_sendRawTransaction, wrapped as the RPC client wraps it.
type sendRefusal struct{}

func (sendRefusal) Error() string {
	return "insufficient funds for gas * price + value: have 0 want 21000000000000"
}
func (sendRefusal) ErrorCode() int { return -32000 }

func refusedSend() error {
	return fmt.Errorf("ethereum outbound RPC request failed: %w", sendRefusal{})
}

// The lanes log through slog's default in tests.
func captureLaneLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

// A settled payout reorged out whose bytes the node refuses, as when the reorg also took the sweep that funded the
// treasury: the answer is logged each cycle and the lane stays healthy, while a node it cannot reach still fails it.
func TestANodeRefusingAReorgedSettledPayoutDoesNotFailTheLane(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sendErr error
		fails   bool
	}{
		{"the node refuses the bytes", refusedSend(), false},
		{"the node cannot be reached", errors.New("dial tcp: connection refused"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, prepared, signed, _ := settledPayoutReorgedOut(t, true)
			want := loadReorgedPayout(t, fixture.db, prepared.WithdrawalID)
			rpc := evictionNode(signed)
			rpc.header = underCap(signed)
			rpc.sendErr = tc.sendErr
			logs := captureLaneLog(t)
			failed := 0
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: rpc}, func(worker *Worker) {
				worker.retryDelay = time.Microsecond
				for range 3 {
					if err := worker.ReconcileNext(t.Context()); err != nil {
						failed++
					}
				}
			})
			if len(rpc.sent) != 3 {
				t.Fatalf("sent %d times over 3 cycles, want the bytes every cycle", len(rpc.sent))
			}
			if tc.fails && failed != 3 || !tc.fails && failed != 0 {
				t.Fatalf("%d of 3 cycles failed, want failing=%t", failed, tc.fails)
			}
			refusals := strings.Count(logs.String(), "the node refused an evicted EVM withdrawal's bytes")
			if !tc.fails && (refusals != 3 || !strings.Contains(logs.String(), prepared.WithdrawalID.String()) ||
				!strings.Contains(logs.String(), "insufficient funds")) {
				t.Fatalf("the refusal was logged %d times: %s; want each cycle, naming the payout and the node's reason",
					refusals, logs.String())
			}
			if tc.fails && refusals != 0 {
				t.Fatalf("an unreachable node was logged as a refusal: %s", logs.String())
			}
			if got := loadReorgedPayout(t, fixture.db, prepared.WithdrawalID); got != want {
				t.Fatalf("the refused resend moved the payout: %+v, was %+v", got, want)
			}
		})
	}
}

// A broadcast payout the node keeps refusing still reaches the consumed-nonce path once another transaction takes
// its nonce: the refusal leaves nothing behind that stops the flag.
func TestARefusedEvictedPayoutIsFlaggedOnceItsNonceIsTaken(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed := evictedPayoutFixture(t)
	rpc := evictionNode(signed)
	rpc.header = underCap(signed)
	rpc.sendErr = refusedSend()
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: rpc}, func(worker *Worker) {
		worker.retryDelay = time.Microsecond
		if err := worker.ReconcileNext(t.Context()); err != nil {
			t.Fatalf("a refused resend failed the cycle: %v", err)
		}
		if flags := loadPayoutFlags(t, fixture.db, prepared.WithdrawalID); len(flags) != 0 || len(rpc.sent) != 1 {
			t.Fatalf("after the refusal: %d sends, flags %+v; want one send and no flag", len(rpc.sent), flags)
		}
		rpc.canonicalNonce = signed.Nonce() + 1
		if err := worker.ReconcileNext(t.Context()); err != nil {
			t.Fatalf("reconcile once the nonce is taken: %v", err)
		}
	})
	flags := loadPayoutFlags(t, fixture.db, prepared.WithdrawalID)
	if len(flags) != 1 || flags[0].Reason != consumedPayoutCode || flags[0].Status != "operator_attention" ||
		len(rpc.sent) != 1 {
		t.Fatalf("flags %+v after %d sends, want one %s flag and no further send", flags, len(rpc.sent),
			consumedPayoutCode)
	}
}

// One worker serves every EVM network: a node that cannot be reached fails the tick, but another network's
// evicted payout still goes out in it, whichever of them the tick reaches first.
func TestAnEvictedPayoutGoesOutWhileAnotherNetworksNodeIsDown(t *testing.T) {
	t.Parallel()
	down, _, signedDown := evictedPayoutFixture(t)
	up := seedPreparationNetwork(t, down.db, "8454")
	withdrawalID := createPreparationWithdrawal(t, up, up.tokenAssetID, "1.25")
	fundPreparationAccount(t, up, up.tokenAssetID, "100")
	fundPreparationAccount(t, up, up.nativeAssetID, "1")
	execution, err := up.store.ClaimForNetworks(t.Context(), "evm-prepare-worker", 3*time.Minute,
		[]uuid.UUID{up.blockchainID})
	if err != nil || execution == nil || execution.Lease.WithdrawalID != withdrawalID {
		t.Fatalf("claim the other network's payout: %+v %v", execution, err)
	}
	seedNonceCursor(t, up, 7)
	prepared, err := up.store.PrepareSignedAttempt(t.Context(), execution.Lease,
		testWallet(t, strings.Repeat("1", 64)), SignedAttemptEstimate{
			ObservedPendingNonce: 7, GasLimit: 65_000,
			MaxPriorityFeePerGas: big.NewInt(1_000_000_000), MaxFeePerGas: big.NewInt(2_000_000_000),
			ProviderID: preparationProviderID,
		})
	if err != nil {
		t.Fatalf("sign the other network's payout: %v", err)
	}
	if err := up.store.AcceptBroadcast(t.Context(), prepared, prepared.TxHash); err != nil {
		t.Fatalf("accept the other network's broadcast: %v", err)
	}
	signedUp := reconciliationTestTransaction(t, prepared.SignedTransactionBytes())

	downNode, upNode := evictionNode(signedDown), evictionNode(signedUp)
	downNode.header, downNode.sendErr = underCap(signedDown), errors.New("dial tcp: connection refused")
	upNode.header = underCap(signedUp)
	// The batch comes in random order: over eight ticks a tick that stopped at the down node would show.
	const ticks = 8
	failed := 0
	asRuntime(t, down, map[uuid.UUID]NodeRPC{down.blockchainID: downNode, up.blockchainID: upNode},
		func(worker *Worker) {
			worker.retryDelay = time.Microsecond
			for range ticks {
				if err := worker.ReconcileNext(t.Context()); err != nil {
					failed++
				}
			}
		})
	if failed != ticks || len(downNode.sent) != ticks || len(upNode.sent) != ticks {
		t.Fatalf("%d of %d ticks failed, %d sends on the down network and %d on the other; want every tick "+
			"failed and each payout sent every tick", failed, ticks, len(downNode.sent), len(upNode.sent))
	}
}

// A reorged settled payout is never flagged, so when its bytes cannot go out the log alone says why.
func TestAReorgedPayoutThatIsNotSentAgainSaysWhy(t *testing.T) {
	for reason, set := range map[string]func(*fakeOutboundNode, *types.Transaction){
		"another transaction took its nonce": func(node *fakeOutboundNode, signed *types.Transaction) {
			node.canonicalNonce = signed.Nonce() + 1
		},
		"its fee cap is below the network's base fee": func(node *fakeOutboundNode, signed *types.Transaction) {
			node.header.BaseFee = new(big.Int).Add(signed.GasFeeCap(), big.NewInt(1))
		},
	} {
		t.Run(reason, func(t *testing.T) {
			fixture, prepared, signed, _ := settledPayoutReorgedOut(t, true)
			rpc := evictionNode(signed)
			rpc.header = underCap(signed)
			set(rpc, signed)
			logs := captureLaneLog(t)
			reconcilePayouts(t, fixture, rpc, 1)
			if len(rpc.sent) != 0 || !strings.Contains(logs.String(), prepared.WithdrawalID.String()) ||
				!strings.Contains(logs.String(), reason) {
				t.Fatalf("%d sends and the log %q, want none and the payout with its reason", len(rpc.sent), logs.String())
			}
		})
	}
}
