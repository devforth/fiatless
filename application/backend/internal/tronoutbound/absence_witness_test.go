package tronoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/pkg/services/tronscan"
)

// Tronscan agreeing with the node, for tests whose subject is something else.
type agreeingTronscan struct{}

func (agreeingTronscan) ConfirmAbsent(context.Context, int64, []string) error { return nil }

func witnessed(config WorkerConfig) WorkerConfig {
	config.Absence = agreeingTronscan{}
	return config
}

const (
	nileGenesis    = "0000000000000000d698d4192c56cb6be724a558448e2684802de4d6cd8690dc"
	mainnetGenesis = "00000000000000001ebf88508a03865c71d452e25f4d51194196a1d22b6653dc"
)

// A Tronscan as a test sets it, recording what it was asked in order.
type fakeTronscan struct {
	genesis   string
	latest    int64
	known     map[string]bool
	lookupErr error
	calls     []string
}

func (f *fakeTronscan) BlockByNumber(_ context.Context, number int64) (tronscan.Block, bool, error) {
	f.calls = append(f.calls, "genesis")
	return tronscan.Block{Number: number, Hash: f.genesis}, number == 0, nil
}

func (f *fakeTronscan) LatestBlock(context.Context) (int64, error) {
	f.calls = append(f.calls, "latest")
	return f.latest, nil
}

func (f *fakeTronscan) TransactionKnown(_ context.Context, txID string) (bool, error) {
	f.calls = append(f.calls, "tx:"+txID[:4])
	return f.known[txID], f.lookupErr
}

func nileWitness(t *testing.T, index *fakeTronscan) *TronscanWitness {
	t.Helper()
	witness, err := NewTronscanWitness(index, "0xcd8690dc")
	if err != nil {
		t.Fatal(err)
	}
	return witness
}

// Only this network's Tronscan, past the block the proof stands on and holding none of the sends, lets a payout end.
func TestOnlyTronscanPastTheProofHoldingNoSendConfirmsItAbsent(t *testing.T) {
	t.Parallel()
	sends := []string{strings.Repeat("aa", 32), strings.Repeat("bb", 32)}
	for name, test := range map[string]struct {
		index fakeTronscan
		want  error
	}{
		"past the proof and unknown": {fakeTronscan{genesis: nileGenesis, latest: 101}, nil},
		"holding a send":             {fakeTronscan{genesis: nileGenesis, latest: 101, known: map[string]bool{sends[1]: true}}, ErrTronscanHoldsTheSend},
		"at the proof's block":       {fakeTronscan{genesis: nileGenesis, latest: 100}, ErrTronscanBehind},
		"behind it":                  {fakeTronscan{genesis: nileGenesis, latest: 40}, ErrTronscanBehind},
		"of another network":         {fakeTronscan{genesis: mainnetGenesis, latest: 101}, ErrTronscanOtherNetwork},
		"answering 404": {fakeTronscan{genesis: nileGenesis, latest: 101,
			lookupErr: &tronscan.StatusError{Path: "/api/transaction-info", Code: http.StatusNotFound}}, ErrTronscanUnanswered},
		"rate limited": {fakeTronscan{genesis: nileGenesis, latest: 101,
			lookupErr: &tronscan.StatusError{Path: "/api/transaction-info", Code: http.StatusTooManyRequests}}, ErrTronscanUnanswered},
		"timing out": {fakeTronscan{genesis: nileGenesis, latest: 101, lookupErr: context.DeadlineExceeded}, ErrTronscanUnanswered},
	} {
		t.Run(name, func(t *testing.T) {
			index := test.index
			err := nileWitness(t, &index).ConfirmAbsent(context.Background(), 100, sends)
			if !errors.Is(err, test.want) || (test.want == nil) != (err == nil) {
				t.Fatalf("ConfirmAbsent = %v, want %v", err, test.want)
			}
		})
	}
}

// Indexed first, every send asked after, each time anew; the network's genesis once.
func TestTronscanIsAskedEachSendAfterItsNewestBlock(t *testing.T) {
	t.Parallel()
	index := &fakeTronscan{genesis: nileGenesis, latest: 101}
	witness := nileWitness(t, index)
	sends := []string{strings.Repeat("aa", 32), strings.Repeat("bb", 32)}
	for range 2 {
		if err := witness.ConfirmAbsent(context.Background(), 100, sends); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"genesis", "latest", "tx:aaaa", "tx:bbbb", "latest", "tx:aaaa", "tx:bbbb"}; !slices.Equal(index.calls, want) {
		t.Fatalf("asked %v, want %v", index.calls, want)
	}
}

// Another network's Tronscan is refused at every ask: its first refusal is not remembered as a check passed.
func TestATronscanOfAnotherNetworkIsRefusedEachTimeItIsAsked(t *testing.T) {
	t.Parallel()
	witness := nileWitness(t, &fakeTronscan{genesis: mainnetGenesis, latest: 101})
	for ask := 1; ask <= 2; ask++ {
		if err := witness.ConfirmAbsent(context.Background(), 100, []string{strings.Repeat("aa", 32)}); !errors.Is(
			err, ErrTronscanOtherNetwork) {
			t.Fatalf("ask %d of another network's Tronscan = %v, want %v", ask, err, ErrTronscanOtherNetwork)
		}
	}
}

func (f adoptionFixture) workerAsking(t *testing.T, witness AbsenceWitness) *Worker {
	t.Helper()
	worker, err := NewWorker(f.store, stubNode{}, f.signer, WorkerConfig{
		Owner: "tron-recovery", NetworkIDs: f.networks(), LeaseDuration: 2 * time.Minute, ExpirationWindow: time.Minute,
		MaximumFeeSun: big.NewInt(1_100_000), ProviderID: "tron-node", Absence: witness,
	})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

// The node leaves the landed payout out of its blocks: both endings wait for Tronscan, the requeue and, on the last
// attempt, the failure that would refund a paid payout (round 31 recheck, item 2). A Tronscan that cannot answer or
// is behind holds as one that knows the send; one past the proof that does not know it ends the payout.
func TestAPayoutTheNodeHidesIsNeitherSignedAgainNorFailedWhileTronscanHoldsIt(t *testing.T) {
	for _, lastAttempt := range []bool{false, true} {
		t.Run(fmt.Sprintf("last attempt %v", lastAttempt), func(t *testing.T) {
			f := newAdoptionFixture(t)
			prepared := f.signAccepted(t, 2*time.Second)
			if lastAttempt {
				f.spendAttempts(t)
			}
			f.waitForExpiry(t, prepared.Expiration)
			// A held recovery changes nothing, so one expired payout meets each Tronscan in turn.
			var (
				worker *Worker
				index  *fakeTronscan
			)
			for _, held := range []struct {
				name  string
				index *fakeTronscan
			}{
				{"knows the send", &fakeTronscan{genesis: nileGenesis, latest: 1 << 40,
					known: map[string]bool{prepared.TxHash: true}}},
				{"is behind", &fakeTronscan{genesis: nileGenesis, latest: 1}},
				{"cannot answer", &fakeTronscan{genesis: nileGenesis, latest: 1 << 40,
					lookupErr: errors.New("connection reset")}},
				{"of another network", &fakeTronscan{genesis: mainnetGenesis, latest: 1 << 40}},
			} {
				// A fresh witness each time: one keeps its first network check.
				index = held.index
				worker = f.workerAsking(t, nileWitness(t, index))
				if err := worker.RecoverExpired(context.Background()); err != nil {
					t.Fatalf("Tronscan %s: recover: %v", held.name, err)
				}
				if err := worker.ProcessNext(context.Background()); err != nil {
					t.Fatalf("Tronscan %s: a cycle after the held recovery: %v", held.name, err)
				}
				if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
					f.withdrawalID); got != "broadcast/1" || f.activeHolds(t) != 2 {
					t.Fatalf("Tronscan %s: the payout is %s with %d holds, want broadcast/1 with both",
						held.name, got, f.activeHolds(t))
				}
				if got := f.scalar(t, `SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = ?`,
					f.withdrawalID); got != 1 {
					t.Fatalf("Tronscan %s: %d intents, want the first alone", held.name, got)
				}
			}

			// Tronscan past the proof, holding none of its sends: the payout ends as the node's proof says.
			index.known, index.lookupErr, index.genesis, index.latest = nil, nil, nileGenesis, 1<<40
			if err := worker.RecoverExpired(context.Background()); err != nil {
				t.Fatalf("recover once Tronscan agrees: %v", err)
			}
			want := "queued - expired_without_inclusion attempts=1 fence=1 lease=none ready"
			if lastAttempt {
				want = "failed - attempts_exhausted attempts=1 fence=1 lease=none not-ready"
			}
			if got := f.text(t, withdrawalState, f.withdrawalID); got != want || f.activeHolds(t) != 0 {
				t.Fatalf("once Tronscan agrees the payout is %q with %d holds, want %q with none",
					got, f.activeHolds(t), want)
			}
		})
	}
}
