package evmsweep

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

// The lane logs through slog's default in tests.
func captureWorkerLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

// The fixture's claim as a leg of kind: a gas top-up signs as the treasury, a token transfer is a plan's second leg.
func (fixture sweepWorkerFixture) asLeg(kind string) {
	fixture.store.claimLease.Kind = kind
	if kind == "token_transfer" {
		fixture.store.claimLease.LegOrdinal, fixture.store.claimLease.PlanLegID = 1, uuid.New()
	}
}

func shownNonce(nonce *uint64) string {
	if nonce == nil {
		return "none"
	}
	return fmt.Sprint(*nonce)
}

// A gas top-up alone reads the treasury's nonce, once, at the reference block (the confirmed one), and its answer
// reaches the cursor check. A deposit wallet's own legs read nothing.
func TestOnlyAGasTopUpReadsTheTreasuryNonceAtTheConfirmedBlock(t *testing.T) {
	for _, kind := range []string{"gas_top_up", "native_transfer", "token_transfer"} {
		t.Run(kind, func(t *testing.T) {
			fixture := newSweepWorkerFixture(t)
			fixture.asLeg(kind)
			answer := uint64(9)
			fixture.node.canonicalNonce = &answer
			if err := fixture.worker.ProcessNext(t.Context()); err != nil {
				t.Fatalf("ProcessNext() error = %v", err)
			}
			reads, confirmed := fixture.node.canonicalReads, fixture.store.preparedObservation.ConfirmedNonce
			if kind != "gas_top_up" {
				if len(reads) != 0 || confirmed != nil {
					t.Fatalf("a %s leg read the nonce at %+v and passed %s on", kind, reads, shownNonce(confirmed))
				}
				return
			}
			if len(reads) != 1 || reads[0].BlockHash == nil ||
				*reads[0].BlockHash != common.HexToHash(fixture.authority.ReferenceBlockHash) ||
				!reads[0].RequireCanonical || confirmed == nil || *confirmed != answer {
				t.Fatalf("the top-up read the nonce at %+v and passed %s on, want one read at the reference block %s "+
					"and its answer %d", reads, shownNonce(confirmed), fixture.authority.ReferenceBlockHash, answer)
			}
		})
	}
}

// It fails open, as the payout lane's does: unread, the top-up signs as before, warned once an outage and not once a
// tick, the recovery logged once, and a later outage warned again.
func TestAnUnreadTreasuryNonceSignsTheTopUpWarnedOncePerOutage(t *testing.T) {
	for _, cause := range []string{"refused", "hangs"} {
		t.Run(cause, func(t *testing.T) {
			fixture := newSweepWorkerFixture(t)
			fixture.asLeg("gas_top_up")
			answer := fixture.prepared.Nonce
			down := func(on bool) {
				fixture.node.mu.Lock()
				defer fixture.node.mu.Unlock()
				fixture.node.canonicalNonce, fixture.node.canonicalHangs = &answer, on && cause == "hangs"
				if on && cause == "refused" {
					fixture.node.canonicalNonce = nil
				}
			}
			logs := captureWorkerLog(t)
			tick := func() *uint64 {
				t.Helper()
				if err := fixture.worker.ProcessNext(t.Context()); err != nil {
					t.Fatalf("ProcessNext() error = %v", err)
				}
				return fixture.store.preparedObservation.ConfirmedNonce
			}
			warned := func() int {
				return strings.Count(logs.String(), "the EVM treasury nonce at the confirmed block went unread")
			}
			down(true)
			for range 2 {
				if confirmed := tick(); confirmed != nil {
					t.Fatalf("an unread nonce passed %d on", *confirmed)
				}
			}
			if fixture.store.prepareCalls != 2 || len(fixture.node.sends) != 2 || warned() != 1 {
				t.Fatalf("prepared %d times, sent %d and warned %d times over two ticks of one outage, want the top-up "+
					"signed and sent each tick as before and one warning: %s", fixture.store.prepareCalls,
					len(fixture.node.sends), warned(), logs.String())
			}
			down(false)
			if confirmed := tick(); confirmed == nil || *confirmed != answer {
				t.Fatalf("once the node answers the top-up passed %s on, want %d", shownNonce(confirmed), answer)
			}
			down(true)
			tick()
			answered := strings.Count(logs.String(), "the EVM treasury nonce at the confirmed block reads again")
			if warned() != 2 || answered != 1 {
				t.Fatalf("logged %s; want two outages warned, with the read answering once between them", logs.String())
			}
			want := fmt.Sprintf("blockchain_id=%s error=%q", fixture.lease.BlockchainID, ErrSweepWorkerNode.Error())
			if !strings.Contains(logs.String(), want) {
				t.Fatalf("logged %s; want the outage named with %s", logs.String(), want)
			}
		})
	}
}

// An outage is per network: one network's unread nonce neither silences another's warning nor stops its top-up.
func TestAnUnreadTreasuryNonceIsWarnedOncePerNetwork(t *testing.T) {
	fixture := newSweepWorkerFixture(t)
	fixture.asLeg("gas_top_up")
	second := uuid.New()
	secondNode := &fakeSweepWorkerNode{
		chainID: big.NewInt(2), head: types.CopyHeader(fixture.node.head),
		reference: types.CopyHeader(fixture.node.reference), nonces: []uint64{fixture.prepared.Nonce},
		lookupErr: ethereum.NotFound, sendHash: fixture.transaction.Hash(),
	}
	secondNetwork, err := NewSweepWorkerNetwork(
		second, 2, "worker-test", secondNode, testSweepPlanningViews(t, second, 2, "worker-test"))
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewSweepWorker(fixture.store, sharedUnitPlanningStore(t), SweepWorkerConfig{
		Owner: fixture.lease.Owner, LeaseDuration: time.Minute, ObservationTimeout: time.Second,
		BroadcastTimeout: time.Second, RetryDelay: time.Second, PlanningPageSize: 250,
	}, []SweepWorkerNetwork{fixture.network, secondNetwork})
	if err != nil {
		t.Fatal(err)
	}
	worker.reobserve = func(context.Context, SweepWorkerNetwork, PreparationLease) error { return nil }
	logs := captureWorkerLog(t)
	networks := map[uuid.UUID]int64{fixture.lease.BlockchainID: 1, second: 2}
	for networkID, chainID := range networks {
		lease, authority := *fixture.store.claimLease, fixture.authority
		lease.BlockchainID, authority.BlockchainID, authority.EIP155ChainID = networkID, networkID, chainID
		fixture.store.claimLease, fixture.store.authority = &lease, authority
		for range 2 {
			if err := worker.ProcessNext(t.Context()); err != nil {
				t.Fatalf("ProcessNext() on %s: %v", networkID, err)
			}
		}
	}
	for networkID := range networks {
		want := fmt.Sprintf("blockchain_id=%s error=", networkID)
		if warned := strings.Count(logs.String(), want); warned != 1 {
			t.Fatalf("warned %d times with %s, want once: %s", warned, want, logs.String())
		}
	}
	if len(fixture.node.sends) != 2 || len(secondNode.sends) != 2 {
		t.Fatalf("the networks sent %d and %d top-ups, want each of its two", len(fixture.node.sends),
			len(secondNode.sends))
	}
}
