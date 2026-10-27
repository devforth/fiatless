package evmsweep

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"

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

// Each leg reads its signing address's nonce once, at the reference block (the confirmed one), and passes the answer
// on: a top-up's for the cursor check, a deposit wallet's leg's for its first nonce. Only a top-up warns an unread one.
func TestEachLegReadsItsNonceAtTheConfirmedBlock(t *testing.T) {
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
			if len(reads) != 1 || reads[0].BlockHash == nil ||
				*reads[0].BlockHash != common.HexToHash(fixture.authority.ReferenceBlockHash) ||
				!reads[0].RequireCanonical || confirmed == nil || *confirmed != answer {
				t.Fatalf("a %s leg read the nonce at %+v and passed %s on, want one read at the reference block %s "+
					"and its answer %d", kind, reads, shownNonce(confirmed), fixture.authority.ReferenceBlockHash, answer)
			}
			if kind == "gas_top_up" {
				return
			}
			logs := captureWorkerLog(t)
			fixture.node.canonicalNonce = nil
			if err := fixture.worker.ProcessNext(t.Context()); err != nil {
				t.Fatalf("ProcessNext() error = %v", err)
			}
			if confirmed := fixture.store.preparedObservation.ConfirmedNonce; confirmed != nil ||
				strings.Contains(logs.String(), "went unread") {
				t.Fatalf("an unread %s leg passed %s on and logged %s; want nothing passed and nothing warned", kind,
					shownNonce(confirmed), logs.String())
			}
		})
	}
}

// A top-up carries the followed reorg depth its adoption of an outside nonce needs; a deposit wallet's leg adopts none.
// A depth the database cannot hold is refused when the lane is built.
func TestATopUpCarriesTheReorgDepthItsAdoptionNeeds(t *testing.T) {
	for _, kind := range []string{"gas_top_up", "native_transfer", "token_transfer"} {
		t.Run(kind, func(t *testing.T) {
			fixture := newSweepWorkerFixture(t)
			fixture.asLeg(kind)
			fixture.worker.reorgDepth = 20
			if err := fixture.worker.ProcessNext(t.Context()); err != nil {
				t.Fatalf("ProcessNext() error = %v", err)
			}
			want := uint64(0)
			if kind == "gas_top_up" {
				want = 20
			}
			if depth := fixture.store.preparedObservation.ReorgDepth; depth != want {
				t.Fatalf("a %s leg was prepared with reorg depth %d, want %d", kind, depth, want)
			}
		})
	}
	fixture := newSweepWorkerFixture(t)
	if _, err := NewSweepWorker(fixture.store, sharedUnitPlanningStore(t), SweepWorkerConfig{
		Owner: fixture.lease.Owner, LeaseDuration: time.Minute, ObservationTimeout: time.Second,
		BroadcastTimeout: time.Second, RetryDelay: time.Second, PlanningPageSize: 250, ReorgDepth: math.MaxInt64 + 1,
	}, []SweepWorkerNetwork{fixture.network}); !errors.Is(err, ErrInvalidSweepWorker) {
		t.Fatalf("a reorg depth past int64 built the lane: %v", err)
	}
}

// A node without the reference block may answer the treasury's nonce there as 0 (ethrex does, nile2's Sepolia node)
// rather than refuse. Below what the gateway's own transactions there had taken it is no answer: the top-up signs as
// when the read fails, warned once an outage with the reason, and the answer is never passed on as the confirmed one.
func TestATreasuryNonceBelowTheGatewaysOwnIsNoAnswer(t *testing.T) {
	fixture := newSweepWorkerFixture(t)
	fixture.asLeg("gas_top_up")
	fixture.store.ownNonces = 3
	answer := uint64(0)
	fixture.node.canonicalNonce = &answer
	logs := captureWorkerLog(t)
	for range 2 {
		if err := fixture.worker.ProcessNext(t.Context()); err != nil {
			t.Fatalf("ProcessNext() error = %v", err)
		}
		if confirmed := fixture.store.preparedObservation.ConfirmedNonce; confirmed != nil {
			t.Fatalf("an answer below the gateway's own 3 nonces passed %d on as the confirmed block's", *confirmed)
		}
	}
	warned := strings.Count(logs.String(), "the EVM treasury nonce at the confirmed block went unread")
	named := fmt.Sprintf("blockchain_id=%s error=%q", fixture.lease.BlockchainID, (&evmoutbound.BelowOwnNoncesError{
		Answer: 0, Own: 3}).Error())
	if warned != 1 || !strings.Contains(logs.String(), named) || len(fixture.node.sends) != 2 {
		t.Fatalf("warned %d times and sent %d top-ups over two ticks; logged %s; want the top-up signed each tick "+
			"as before and one warning naming %s", warned, len(fixture.node.sends), logs.String(), named)
	}
	answer = 3
	if err := fixture.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("ProcessNext() error = %v", err)
	}
	if confirmed := fixture.store.preparedObservation.ConfirmedNonce; confirmed == nil || *confirmed != 3 {
		t.Fatalf("an answer at the gateway's own nonces passed %s on, want 3", shownNonce(confirmed))
	}
	if strings.Count(logs.String(), "the EVM treasury nonce at the confirmed block reads again") != 1 {
		t.Fatalf("logged %s; want the read answering again logged once", logs.String())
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
