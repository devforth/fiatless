package xrploutbound

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// rippled under fee escalation: a dry run need not apply the queue's fee, so it passes, while each submit of a
// payment under the floor is queued or refused and nothing lands.
type escalatedNode struct {
	floor     uint64
	answer    string
	validated int64
	submitted []string
}

func (n *escalatedNode) AccountState(context.Context, string) (AccountState, error) {
	return AccountState{Sequence: 10, ValidatedLedger: uint32(n.validated), BalanceDrops: 1_000_000_000}, nil
}

func (n *escalatedNode) NetworkReserve(context.Context) (NetworkReserve, error) {
	return NetworkReserve{BaseDrops: 10_000_000, IncrementDrops: 2_000_000, FeeFloorDrops: n.floor}, nil
}

func (n *escalatedNode) TrustLine(context.Context, string, string, string) (TrustLine, error) {
	return TrustLine{}, errors.New("this lane pays XRP")
}

func (n *escalatedNode) Simulate(context.Context, map[string]any) (string, error) {
	return "tesSUCCESS", nil
}

func (n *escalatedNode) Submit(_ context.Context, blob string) (SendOutcome, string, error) {
	n.submitted = append(n.submitted, n.answer)
	outcome := classifyEngineResult(n.answer)
	if outcome == SendAccepted {
		raw, err := hex.DecodeString(blob)
		if err != nil {
			return SendAmbiguous, "", err
		}
		hash, err := HashSignedBlob(raw)
		return outcome, hash, err
	}
	return outcome, "", fmt.Errorf("XRPL submit was %s: %s", outcome, n.answer)
}

// Sent under the floor, each window the payment missed spent an attempt, and ten ended it attempts_exhausted.
func TestAPayoutUnderTheNodesFeeFloorWaitsUnclaimed(t *testing.T) {
	for _, answer := range []string{"telINSUF_FEE_P", "telCAN_NOT_QUEUE_FEE", "terQUEUED"} {
		t.Run(answer, func(t *testing.T) {
			f := newFixture(t)
			node := &escalatedNode{floor: 21, answer: answer, validated: 1000}
			worker, err := NewWorker(f.store, node, f.signer, WorkerConfig{
				Owner: "xrpl-worker", ProviderID: "rippled", NetworkIDs: []uuid.UUID{f.blockchainID},
				LeaseDuration: 5 * time.Minute, LedgerWindow: 20, FeeDrops: 20, RetryDelay: 0,
			})
			if err != nil {
				t.Fatalf("build the worker: %v", err)
			}
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(previous)
			ctx := context.Background()
			for window := 1; window <= 3; window++ {
				if err := worker.ProcessNext(ctx); err != nil {
					t.Fatalf("window %d: %v", window, err)
				}
				last := node.validated + 20
				f.ingestThrough(t, last+1)
				node.validated = last + 2
				f.drainRecovery(t, node)
			}
			if got := f.scalar(t, `SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '')
				FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "queued/0/"+feeFloorHeldBackCode ||
				len(node.submitted) != 0 {
				t.Fatalf("under the floor the payout is %s after %v, want queued/0/%s and no submit",
					got, node.submitted, feeFloorHeldBackCode)
			}
			if !strings.Contains(logs.String(), "raise XRPL_OUTBOUND_FEE_DROPS to at least the floor and recreate "+
				"the api with the new environment") {
				t.Fatalf("the wait does not name its next step:\n%s", logs.String())
			}

			// The load falls: the payout goes out on its first attempt.
			node.floor, node.answer = 20, "tesSUCCESS"
			if err := worker.ProcessNext(ctx); err != nil {
				t.Fatalf("at the floor: %v", err)
			}
			if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
				f.withdrawalID); got != "broadcast/1" || len(node.submitted) != 1 {
				t.Fatalf("at the floor the payout is %s after %v, want broadcast/1 and one submit", got, node.submitted)
			}
		})
	}
}

// The wait is a due payout's: one with no attempt left waits for no node, so it keeps why its last attempt ended.
func TestAWaitIsNamedOnlyOnAPayoutWithAnAttemptLeft(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx, networks := context.Background(), []uuid.UUID{f.blockchainID}
	lease, err := f.store.Claim(ctx, "worker-1", networks, time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := f.store.ReleaseClaim(ctx, lease.Lease, 0, "signing_failed"); err != nil {
		t.Fatalf("release: %v", err)
	}
	mustExec(t, f.db, `UPDATE withdrawals SET max_attempts = attempt_count WHERE id = ?`, f.withdrawalID)
	due := f.seedPayout(t, "1")
	if err := f.store.markWaiting(ctx, networks, feeFloorHeldBackCode); err != nil {
		t.Fatal(err)
	}
	const named = `SELECT COALESCE(last_error, '-') FROM withdrawals WHERE id = ?`
	if spent, waiting := f.scalar(t, named, f.withdrawalID), f.scalar(t, named, due); spent != "signing_failed" ||
		waiting != feeFloorHeldBackCode {
		t.Fatalf("the spent payout names %s and the due one %s, want signing_failed and %s", spent, waiting,
			feeFloorHeldBackCode)
	}
}

func TestTheFeeFloorIsTheBaseFeeScaledByTheLoadTheNodeEnforces(t *testing.T) {
	t.Parallel()
	for state, want := range map[string]uint64{
		`"load_base":256,"load_factor":256,`: 10,
		// Rounded up: one fee level over is a drop more.
		`"load_base":256,"load_factor":513,`: 21,
		``:                                   0,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `{"result":{"state":{%s"validated_ledger":{"base_fee":10,"reserve_base":1000000,`+
				`"reserve_inc":200000}},"status":"success"}}`, state)
		}))
		node, err := NewNodeRPC(server.URL, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		reserve, err := node.NetworkReserve(context.Background())
		server.Close()
		if err != nil || reserve.FeeFloorDrops != want {
			t.Fatalf("server_state {%s}: floor %d (%v), want %d", state, reserve.FeeFloorDrops, err, want)
		}
	}
	if got := feeFloorDrops(10, math.MaxUint64/2, 256); got != math.MaxUint64 {
		t.Fatalf("a load past scaling reads %d, want the saturated floor", got)
	}
}
