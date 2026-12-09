package bitcoinoutbound

import (
	"bytes"
	"context"
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Answers as told and keeps every wire it was handed.
type scriptedNode struct {
	outcome SendOutcome
	err     error
	wires   [][]byte
}

func (n *scriptedNode) SendRaw(_ context.Context, wire []byte) (SendOutcome, string, error) {
	n.wires = append(n.wires, append([]byte(nil), wire...))
	return n.outcome, "", n.err
}

func (n *scriptedNode) TestMempoolAccept(context.Context, []byte) (string, error) { return "", nil }

// Two deposit coins, one run opened and its first send answered by the node.
func (f *outboundFixture) heldConsolidation(t *testing.T, node Node, fees FeeSource) (*Worker, uuid.UUID) {
	t.Helper()
	return f.heldConsolidationOn(t, f.store, node, fees)
}

func (f *outboundFixture) heldConsolidationOn(
	t *testing.T, store *Store, node Node, fees FeeSource,
) (*Worker, uuid.UUID) {
	t.Helper()
	f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	f.fundDeposit(t, 22, strings.Repeat("b2", 32), 0, 600_000)
	worker := f.sweepWorkerOn(t, store, node, fees)
	if err := worker.OpenSweep(context.Background(), f.sweepNetwork(), f.sweepSettings()); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	_ = worker.SweepNext(context.Background(), f.sweepSettings())
	runID, err := uuid.Parse(f.scalar(t, `SELECT id::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?`,
		f.blockchainID))
	if err != nil {
		t.Fatalf("read the run: %v", err)
	}
	return worker, runID
}

// status/attempts/intents/reserved coins
func (f *outboundFixture) sweepState(t *testing.T, runID uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `
		SELECT run.status || '/' || run.attempt_count || '/' ||
		       (SELECT count(*) FROM bitcoin_sweep_intents WHERE run_id = run.id) || '/' ||
		       (SELECT count(*) FROM bitcoin_utxos WHERE blockchain_id = run.blockchain_id AND status = 'reserved')
		  FROM bitcoin_sweep_runs AS run WHERE run.id = ?`, runID)
}

func (f *outboundFixture) rebroadcastDue(t *testing.T, runID uuid.UUID) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE bitcoin_sweep_runs SET next_attempt_at = clock_timestamp() - interval '1 second'
		 WHERE id = ? AND status = 'broadcast'`, runID)
}

func (f *outboundFixture) maxSweepAttempts(t *testing.T, runID uuid.UUID) int {
	t.Helper()
	attempts, err := strconv.Atoi(f.scalar(t, `SELECT max_attempts::text FROM bitcoin_sweep_runs WHERE id = ?`, runID))
	if err != nil {
		t.Fatalf("read max_attempts: %v", err)
	}
	return attempts
}

// Longer than the attempt budget without an answer or a fee estimate; the healthy node then gets the same bytes.
func TestANodeOutageNeverRetiresACoinHoldingConsolidation(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	node := &scriptedNode{outcome: SendAmbiguous, err: errors.New("read tcp: connection reset by peer")}
	fees := &stubFees{rate: 10}
	worker, runID := fixture.heldConsolidation(t, node, fees)
	ctx := context.Background()

	fees.err, fees.rate = bitcoinutxo.ErrFeeRateUnavailable, 0
	for cycle := 0; cycle < fixture.maxSweepAttempts(t, runID)+2; cycle++ {
		fixture.lapseSweepLease(t, runID)
		if err := worker.SweepNext(ctx, fixture.sweepSettings()); !errors.Is(err, ErrSweepNotSent) {
			t.Fatalf("outage cycle %d = %v, want the unanswered resend", cycle, err)
		}
	}
	if got := fixture.sweepState(t, runID); got != "signing/1/1/2" {
		t.Fatalf("after the outage the run is %s, want signing/1/1/2: nothing spent, nothing re-signed", got)
	}

	fees.err, fees.rate = nil, 10
	node.outcome, node.err = SendAccepted, nil
	fixture.lapseSweepLease(t, runID)
	if err := worker.SweepNext(ctx, fixture.sweepSettings()); err != nil {
		t.Fatalf("the healthy node's cycle: %v", err)
	}
	if got := fixture.sweepState(t, runID); got != "broadcast/1/1/2" {
		t.Fatalf("with the node back the run is %s, want broadcast/1/1/2", got)
	}
	if !bytes.Equal(node.wires[len(node.wires)-1], fixture.sweepWire(t)) {
		t.Fatal("the healthy node was handed bytes other than the signed consolidation's")
	}
}

// A node still starting refuses every call; that is back-pressure, so the budget outlasts any restart.
func TestANodeStillStartingSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	node := &scriptedNode{outcome: SendAccepted}
	worker, runID := fixture.heldConsolidation(t, node, &stubFees{rate: 10})
	fixture.rebroadcastDue(t, runID)
	node.outcome, node.err = SendRejected, &chainbitcoin.RPCError{Code: -28, Message: "Loading block index…"}
	ctx := context.Background()
	for cycle := 0; cycle < fixture.maxSweepAttempts(t, runID)+2; cycle++ {
		if err := worker.SweepNext(ctx, fixture.sweepSettings()); !errors.Is(err, ErrSweepNotSent) {
			t.Fatalf("warm-up cycle %d = %v, want the refused resend", cycle, err)
		}
		fixture.lapseSweepLease(t, runID)
	}
	if got := fixture.sweepState(t, runID); got != "signing/1/1/2" {
		t.Fatalf("after the node's warm-up the run is %s, want signing/1/1/2: nothing spent", got)
	}
	node.outcome, node.err = SendAccepted, nil
	if err := worker.SweepNext(ctx, fixture.sweepSettings()); err != nil {
		t.Fatalf("the started node's cycle: %v", err)
	}
	if got := fixture.sweepState(t, runID); got != "broadcast/1/1/2" {
		t.Fatalf("with the node started the run is %s, want broadcast/1/1/2", got)
	}
}

// Evicted or lost in a restart: the same bytes go out again once the interval passes, and only then.
func TestADroppedConsolidationIsSentAgainUntilTheChainHasIt(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	node := &scriptedNode{outcome: SendAccepted}
	ctx := context.Background()
	var runID uuid.UUID
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatalf("build the runtime store: %v", err)
		}
		var worker *Worker
		worker, runID = fixture.heldConsolidationOn(t, store, node, &stubFees{rate: 10})

		fixture.sweepCycles(t, worker, 1)
		if len(node.wires) != 1 {
			t.Fatalf("resent %d times before the interval passed", len(node.wires)-1)
		}
		fixture.rebroadcastDue(t, runID)
		fixture.fundDeposit(t, 23, strings.Repeat("c4", 32), 0, 700_000)
		for cycle := 0; cycle < 3; cycle++ {
			fixture.sweepCycles(t, worker, 1)
			if err := worker.LinkSweeps(ctx, fixture.sweepSettings()); err != nil {
				t.Fatalf("link cycle %d: %v", cycle, err)
			}
			if err := worker.SettleSweeps(ctx, fixture.sweepSettings()); err != nil {
				t.Fatalf("settle cycle %d: %v", cycle, err)
			}
		}
	})
	if len(node.wires) != 2 || !bytes.Equal(node.wires[1], fixture.sweepWire(t)) {
		t.Fatalf("the node got %d sends, want the original and one resend of the same bytes", len(node.wires))
	}
	if got := fixture.sweepState(t, runID); got != "broadcast/1/1/2" {
		t.Fatalf("after the resend the run is %s, want broadcast/1/1/2", got)
	}
	if got := fixture.scalar(t, `
		SELECT string_agg(status, ',' ORDER BY started_at) FROM bitcoin_sweep_broadcast_attempts
		 WHERE run_id = ?`, runID); got != "accepted,accepted" {
		t.Fatalf("attempts = %s, want the send and the resend of the one version, both accepted", got)
	}
	if got := fixture.scalar(t, `
		SELECT (next_attempt_at > clock_timestamp())::text FROM bitcoin_sweep_runs WHERE id = ?`, runID); got != "true" {
		t.Fatal("the resent consolidation is due again at once")
	}
}

// Two workers never hold one version's send open at once.
func TestOneSendOfAVersionIsOpenAtATime(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	_, runID := fixture.heldConsolidation(t,
		&scriptedNode{outcome: SendAmbiguous, err: errors.New("connection reset")}, &stubFees{rate: 10})
	fixture.lapseSweepLease(t, runID)
	ctx := context.Background()
	run, err := fixture.store.ClaimSweep(ctx, "sweep-worker", []uuid.UUID{fixture.blockchainID}, time.Hour)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	policy := SweepPolicy{MinimumSweepSat: 10_000, CoinLeaseDuration: time.Hour, ProviderID: "bitcoin-core"}
	if _, err := fixture.store.RedriveSweep(ctx, *run, fixture.sweepSigner(t), 10, policy); err != nil {
		t.Fatalf("open the resend: %v", err)
	}
	_, err = fixture.store.RedriveSweep(ctx, *run, fixture.sweepSigner(t), 10, policy)
	testutil.RequireRefusal(t, err, "23505", "uq_bitcoin_sweep_broadcast_attempts_open", "a second open send")
}

func TestAConsolidationOnChainIsNotSentAgain(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	node := &scriptedNode{outcome: SendAccepted}
	worker, runID := fixture.heldConsolidation(t, node, &stubFees{rate: 10})
	landed := fixture.observeDetected(t, fixture.scalar(t, `SELECT txid FROM bitcoin_sweep_intents WHERE run_id = ?`, runID))
	fixture.rebroadcastDue(t, runID)
	fixture.sweepCycles(t, worker, 2)
	if len(node.wires) != 1 {
		t.Fatalf("a consolidation already on chain was sent %d more times", len(node.wires)-1)
	}

	// A reorg took its block: it is off chain again, so it goes out again.
	mustExec(t, fixture.db, `UPDATE chain_transactions SET state = 'reverted', reverted_at = now() WHERE id = ?`, landed)
	fixture.sweepCycles(t, worker, 1)
	if len(node.wires) != 2 {
		t.Fatalf("a consolidation a reorg took off chain was sent %d more times, want 1", len(node.wires)-1)
	}
}

// A refused resend is replaced only by a dearer version: the same rate would sign the same bytes.
func TestARefusedResendIsRepricedOnlyAboveTheRefusedRate(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	node := &scriptedNode{outcome: SendAccepted}
	fees := &stubFees{rate: 10}
	worker, runID := fixture.heldConsolidation(t, node, fees)
	ctx := context.Background()

	fixture.rebroadcastDue(t, runID)
	node.outcome, node.err = SendRejected, errors.New("mempool min fee not met")
	for cycle := 0; cycle < 2; cycle++ {
		if err := worker.SweepNext(ctx, fixture.sweepSettings()); !errors.Is(err, ErrSweepNotSent) {
			t.Fatalf("refused cycle %d = %v, want the refused resend", cycle, err)
		}
		fixture.lapseSweepLease(t, runID)
	}
	if got := fixture.sweepState(t, runID); got != "signing/2/1/2" {
		t.Fatalf("after two refusals at an unchanged rate the run is %s, want signing/2/1/2", got)
	}

	fees.rate = 12
	node.outcome, node.err = SendAccepted, nil
	if err := worker.SweepNext(ctx, fixture.sweepSettings()); err != nil {
		t.Fatalf("the re-priced cycle: %v", err)
	}
	if got := fixture.sweepState(t, runID); got != "broadcast/3/2/2" {
		t.Fatalf("after the estimate rose the run is %s, want broadcast/3/2/2", got)
	}
	if got := fixture.scalar(t, `
		SELECT string_agg(fee_rate_sat_per_vbyte::text, ',' ORDER BY created_at)
		  FROM bitcoin_sweep_intents WHERE run_id = ?`, runID); got != "10,12" {
		t.Fatalf("versions signed at %s sat/vB, want 10,12", got)
	}
}

// A run that once re-signed cheaper is re-priced only above its dearest version, which may be the one in mempools.
func TestARepriceIsDearerThanEveryVersionNotJustTheLatest(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	node := &scriptedNode{outcome: SendAccepted}
	worker, runID := fixture.heldConsolidation(t, node, &stubFees{rate: 12})
	ctx := context.Background()

	fixture.rebroadcastDue(t, runID)
	run, err := fixture.store.ClaimSweep(ctx, "sweep-worker", []uuid.UUID{fixture.blockchainID}, time.Hour)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	cheaper, err := fixture.store.PrepareSweep(ctx, *run, fixture.sweepSigner(t), 10, SweepPolicy{
		MinimumSweepSat: 10_000, CoinLeaseDuration: time.Hour, ProviderID: "bitcoin-core",
	})
	if err != nil {
		t.Fatalf("sign a cheaper version: %v", err)
	}
	if _, err := fixture.store.SendSweep(ctx, cheaper, func(context.Context, []byte) (SendOutcome, string, error) {
		return SendRejected, "", errors.New("insufficient fee")
	}); err != nil {
		t.Fatalf("refuse the cheaper version: %v", err)
	}

	fixture.lapseSweepLease(t, runID)
	if err := worker.SweepNext(ctx, fixture.sweepSettings()); err != nil {
		t.Fatalf("a cycle at the dearest version's own rate: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT string_agg(fee_rate_sat_per_vbyte::text, ',' ORDER BY created_at)
		  FROM bitcoin_sweep_intents WHERE run_id = ?`, runID); got != "12,10" {
		t.Fatalf("versions signed at %s sat/vB, want 12,10 and nothing re-signed", got)
	}
	if !bytes.Equal(node.wires[len(node.wires)-1], cheaper.SignedBytes()) {
		t.Fatal("the cycle did not resend the latest version's bytes")
	}
}

// A dearer version the coins cannot pay for is a wait: the old bytes go out again instead.
func TestARepriceTheCoinsCannotAffordResendsTheOldBytes(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	node := &scriptedNode{outcome: SendAccepted}
	fees := &stubFees{rate: 10}
	worker, runID := fixture.heldConsolidation(t, node, fees)
	fixture.rebroadcastDue(t, runID)
	node.outcome, node.err = SendRejected, errors.New("mempool min fee not met")
	ctx := context.Background()
	if err := worker.SweepNext(ctx, fixture.sweepSettings()); !errors.Is(err, ErrSweepNotSent) {
		t.Fatalf("the refused resend = %v", err)
	}

	// 6,000 sat/vB over two coins costs more than the million they hold.
	fees.rate = 6_000
	node.outcome, node.err = SendAccepted, nil
	fixture.lapseSweepLease(t, runID)
	if err := worker.SweepNext(ctx, fixture.sweepSettings()); err != nil {
		t.Fatalf("a re-price the coins cannot afford: %v", err)
	}
	if got := fixture.sweepState(t, runID); got != "broadcast/2/1/2" {
		t.Fatalf("the run is %s, want broadcast/2/1/2: the old version resent", got)
	}
	if !bytes.Equal(node.wires[len(node.wires)-1], fixture.sweepWire(t)) {
		t.Fatal("the cycle did not resend the signed version's bytes")
	}
}

// The stored bytes are what a resend trusts, so bytes that no longer match their digest never leave.
func TestStoredBytesThatDoNotMatchTheirDigestAreNeverSent(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	node := &scriptedNode{outcome: SendAccepted}
	worker, runID := fixture.heldConsolidation(t, node, &stubFees{rate: 10})
	// Intents are immutable; this throwaway database may corrupt one.
	mustExec(t, fixture.db, `ALTER TABLE bitcoin_sweep_intents DISABLE TRIGGER bitcoin_sweep_intents_immutable`)
	const tamper = `
		UPDATE bitcoin_sweep_intents SET signed_transaction_bytes = signed_transaction_bytes || '\x00'::bytea
		 WHERE run_id = ?`
	testutil.RequireRefusal(t, fixture.db.Exec(tamper, runID).Error, "23514",
		"ck_bitcoin_sweep_intents_exact_bytes", "alter a new row's bytes")
	// The CHECK is NOT VALID: a row older than it was never checked, which is what this one stands for.
	mustExec(t, fixture.db, `ALTER TABLE bitcoin_sweep_intents DROP CONSTRAINT ck_bitcoin_sweep_intents_exact_bytes`)
	mustExec(t, fixture.db, tamper, runID)
	fixture.rebroadcastDue(t, runID)
	err := worker.SweepNext(context.Background(), fixture.sweepSettings())
	if !errors.Is(err, ErrSweepConflict) || !strings.Contains(err.Error(), "does not match its recorded digest") {
		t.Fatalf("a resend of altered bytes = %v, want the digest refusal", err)
	}
	if len(node.wires) != 1 {
		t.Fatalf("altered bytes reached the node: %d sends", len(node.wires))
	}
}

// An accepted version that waited past the bound is replaced once fees rise past its rate, and only then.
func TestAStaleConsolidationIsRepricedWhenTheEstimateRises(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	node := &scriptedNode{outcome: SendAccepted}
	fees := &stubFees{rate: 10}
	worker, runID := fixture.heldConsolidation(t, node, fees)
	ctx := context.Background()

	fees.rate = 11
	fixture.rebroadcastDue(t, runID)
	if err := worker.SweepNext(ctx, fixture.sweepSettings()); err != nil {
		t.Fatalf("the fresh resend at a risen estimate: %v", err)
	}
	if got := fixture.sweepState(t, runID); got != "broadcast/1/1/2" {
		t.Fatalf("a version inside the bound was re-signed: the run is %s, want broadcast/1/1/2", got)
	}

	// Intents are immutable; this throwaway database may age one.
	mustExec(t, fixture.db, `ALTER TABLE bitcoin_sweep_intents DISABLE TRIGGER bitcoin_sweep_intents_immutable`)
	mustExec(t, fixture.db, `
		UPDATE bitcoin_sweep_intents SET created_at = clock_timestamp() - interval '3 hours' WHERE run_id = ?`, runID)
	fees.rate = 10
	fixture.rebroadcastDue(t, runID)
	if err := worker.SweepNext(ctx, fixture.sweepSettings()); err != nil {
		t.Fatalf("the stale resend at an unchanged estimate: %v", err)
	}
	if got := fixture.sweepState(t, runID); got != "broadcast/1/1/2" {
		t.Fatalf("a stale version at an unchanged estimate left the run %s, want broadcast/1/1/2", got)
	}

	fees.rate = 11
	fixture.rebroadcastDue(t, runID)
	if err := worker.SweepNext(ctx, fixture.sweepSettings()); err != nil {
		t.Fatalf("the re-priced cycle: %v", err)
	}
	if got := fixture.sweepState(t, runID); got != "broadcast/1/2/2" {
		t.Fatalf("after the estimate rose the stale run is %s, want broadcast/1/2/2", got)
	}
}

// Refused on every send, the bytes never left the node: at the budget's end the coins go back and the slot frees.
func TestAConsolidationEveryNodeRefusedGivesItsCoinsBack(t *testing.T) {
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	fixture.fundDeposit(t, 22, strings.Repeat("b2", 32), 0, 600_000)
	node := &scriptedNode{outcome: SendRejected, err: errors.New("non-mandatory-script-verify-flag")}
	ctx := context.Background()
	settings := fixture.sweepSettings()

	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatalf("build the runtime store: %v", err)
		}
		worker, err := NewWorker(store, node, &stubFees{rate: 10}, fixture.sweepSigner(t), WorkerConfig{
			Owner: "sweep-worker", NetworkIDs: []uuid.UUID{fixture.blockchainID},
			LeaseDuration: 5 * time.Minute, CoinLeaseDuration: 10 * time.Minute,
			RetryDelay: time.Second, ProviderID: "bitcoin-core",
		})
		if err != nil {
			t.Fatalf("build the runtime worker: %v", err)
		}
		if err := worker.OpenSweep(ctx, fixture.sweepNetwork(), settings); err != nil {
			t.Fatalf("open a sweep: %v", err)
		}
		runID := fixture.scalar(t, `SELECT id::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?`, fixture.blockchainID)
		for cycle := 0; ; cycle++ {
			err := worker.SweepNext(ctx, settings)
			if fixture.scalar(t, `SELECT status FROM bitcoin_sweep_runs WHERE id = ?`, runID) == "failed" {
				if err != nil {
					t.Fatalf("the retiring cycle reported %v", err)
				}
				break
			}
			if !errors.Is(err, ErrSweepNotSent) {
				t.Fatalf("cycle %d = %v, want the refused send", cycle, err)
			}
			if got := fixture.scalar(t, `
				SELECT count(*)::text FROM bitcoin_utxos WHERE blockchain_id = ? AND status = 'reserved'`,
				fixture.blockchainID); got != "2" {
				t.Fatalf("cycle %d: %s coins held before the budget ran out, want 2", cycle, got)
			}
			if cycle > 40 {
				t.Fatal("a consolidation every node refused was never retired")
			}
			mustExec(t, fixture.db, `
				UPDATE bitcoin_sweep_runs
				   SET lease_acquired_at = clock_timestamp() - interval '2 minutes',
				       lease_expires_at = clock_timestamp() - interval '1 minute'
				 WHERE id = ?::uuid`, runID)
		}
		if got := fixture.scalar(t, `
			SELECT run.failure_code || '/' || (run.attempt_count = run.max_attempts) || '/' ||
			       reservation.status || '/' || reservation.release_reason_code || '/' ||
			       (SELECT count(*) FROM bitcoin_utxos WHERE blockchain_id = run.blockchain_id AND status = 'available')
			  FROM bitcoin_sweep_runs AS run
			  JOIN bitcoin_utxo_reservations AS reservation ON reservation.id = run.reservation_id
			 WHERE run.id = ?::uuid`, runID); got != "every_send_refused/true/released/every_send_refused/2" {
			t.Fatalf("retired run = %s, want every_send_refused/true/released/every_send_refused/2", got)
		}

		node.outcome, node.err = SendAccepted, nil
		if err := worker.OpenSweep(ctx, fixture.sweepNetwork(), settings); err != nil {
			t.Fatalf("open after the retirement: %v", err)
		}
		if err := worker.SweepNext(ctx, settings); err != nil {
			t.Fatalf("sweep after the retirement: %v", err)
		}
	})
	if got := fixture.scalar(t, `
		SELECT string_agg(status, ',' ORDER BY created_at) FROM bitcoin_sweep_runs WHERE blockchain_id = ?`,
		fixture.blockchainID); got != "failed,broadcast" {
		t.Fatalf("runs = %s, want the retired one and a new one that consolidated the same coins", got)
	}
}

// One lost answer means the bytes may be in a mempool: the coins stay held however many refusals follow.
func TestAConsolidationThatMayHaveBeenSentKeepsItsCoinsPastItsBudget(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	node := &scriptedNode{outcome: SendAmbiguous, err: errors.New("context deadline exceeded")}
	worker, runID := fixture.heldConsolidation(t, node, &stubFees{rate: 10})

	node.outcome, node.err = SendRejected, errors.New("mempool min fee not met")
	// A new deposit gives the open task a run to open, had it retired this one.
	fixture.fundDeposit(t, 23, strings.Repeat("c4", 32), 0, 700_000)
	for cycle := 0; cycle < fixture.maxSweepAttempts(t, runID)+3; cycle++ {
		fixture.lapseSweepLease(t, runID)
		if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), fixture.sweepSettings()); err != nil {
			t.Fatalf("open cycle %d: %v", cycle, err)
		}
		if got := fixture.scalar(t, `SELECT status FROM bitcoin_sweep_runs WHERE id = ?`, runID); got != "signing" {
			t.Fatalf("cycle %d: opening a run retired this one to %s while it holds coins", cycle, got)
		}
		if err := worker.SweepNext(context.Background(), fixture.sweepSettings()); !errors.Is(err, ErrSweepNotSent) {
			t.Fatalf("cycle %d = %v, want the refused resend and nothing else", cycle, err)
		}
	}
	max := strconv.Itoa(fixture.maxSweepAttempts(t, runID))
	if got := fixture.sweepState(t, runID); got != "signing/"+max+"/1/2" {
		t.Fatalf("the run is %s, want signing/%s/1/2: held, resending, never released", got, max)
	}
}

// A coin every version spends went elsewhere, so none can confirm: the rest go back at once.
func TestAConsolidationWhoseCoinWentElsewhereGivesTheRestBack(t *testing.T) {
	t.Parallel()
	for _, sent := range []SendOutcome{SendAmbiguous, SendAccepted} {
		t.Run(string(sent), func(t *testing.T) {
			fixture := newOutboundFixture(t)
			node := &scriptedNode{outcome: sent}
			if sent != SendAccepted {
				node.err = errors.New("connection reset")
			}
			worker, runID := fixture.heldConsolidation(t, node, &stubFees{rate: 10})
			coins := fixture.reservedCoins(t)
			fixture.observeSpend(t, strings.Repeat("9e", 32), []string{coins[0].outpoint})

			if sent != SendAccepted {
				fixture.lapseSweepLease(t, runID)
			}
			if err := worker.SweepNext(context.Background(), fixture.sweepSettings()); err != nil {
				t.Fatalf("the retiring cycle: %v", err)
			}
			if got := fixture.scalar(t, `
				SELECT run.status || '/' || COALESCE(run.failure_code, '-') || '/' || reservation.status || '/' ||
				       (SELECT count(*) FROM bitcoin_utxos WHERE blockchain_id = run.blockchain_id AND status = 'available')
				  FROM bitcoin_sweep_runs AS run
				  JOIN bitcoin_utxo_reservations AS reservation ON reservation.id = run.reservation_id
				 WHERE run.id = ?`, runID); got != "failed/coins_spent_elsewhere/released/1" {
				t.Fatalf("run = %s, want failed/coins_spent_elsewhere/released/1", got)
			}
		})
	}
}

// Our own version spends the coins too: that settles the run, it is never a conflict.
func TestALandedConsolidationIsSettledNotRetired(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	worker, runID := fixture.heldConsolidation(t, &scriptedNode{outcome: SendAccepted}, &stubFees{rate: 10})
	var (
		txid                string
		treasurySat, feeSat int64
	)
	if err := fixture.db.Raw(`SELECT txid, treasury_sat, fee_sat FROM bitcoin_sweep_intents WHERE run_id = ?`,
		runID).Row().Scan(&txid, &treasurySat, &feeSat); err != nil {
		t.Fatalf("read the consolidation: %v", err)
	}
	fixture.observeConsolidation(t, txid, fixture.reservedCoins(t), treasurySat, feeSat)

	ctx := context.Background()
	if err := worker.SweepNext(ctx, fixture.sweepSettings()); err != nil {
		t.Fatalf("the cycle after the landing: %v", err)
	}
	if err := worker.LinkSweeps(ctx, fixture.sweepSettings()); err != nil {
		t.Fatalf("link: %v", err)
	}
	if err := worker.SettleSweeps(ctx, fixture.sweepSettings()); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT status || '/' || COALESCE(failure_code, '-') FROM bitcoin_sweep_runs WHERE id = ?`,
		runID); got != "confirmed/-" {
		t.Fatalf("the landed consolidation is %s, want confirmed/-", got)
	}
}

// The schema is the authority: only a proof that no version can land lets signed coins go back.
func TestTheReleaseGuardAdmitsOnlyAConsolidationThatCannotLand(t *testing.T) {
	release := func(t *testing.T, fixture *outboundFixture, runID uuid.UUID) error {
		t.Helper()
		return fixture.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`
				UPDATE bitcoin_utxos SET status = 'available', reserved_by_reservation_id = NULL,
				       updated_at = clock_timestamp()
				 WHERE reserved_by_reservation_id = (SELECT reservation_id FROM bitcoin_sweep_runs WHERE id = ?)`,
				runID).Error; err != nil {
				return err
			}
			return tx.Exec(`
				UPDATE bitcoin_utxo_reservations
				   SET status = 'released', release_reason_code = 'test', released_by = 'test',
				       terminal_at = clock_timestamp(), lease_owner = NULL,
				       lease_acquired_at = NULL, lease_expires_at = NULL
				 WHERE id = (SELECT reservation_id FROM bitcoin_sweep_runs WHERE id = ?)`, runID).Error
		})
	}
	for name, outcome := range map[string]SendOutcome{"accepted": SendAccepted, "unanswered": SendAmbiguous} {
		t.Run(name, func(t *testing.T) {
			fixture := newOutboundFixture(t)
			node := &scriptedNode{outcome: outcome}
			if outcome != SendAccepted {
				node.err = errors.New("connection reset")
			}
			_, runID := fixture.heldConsolidation(t, node, &stubFees{rate: 10})
			testutil.RequireRefusal(t, release(t, fixture, runID), "55000",
				"cannot be released while a version it signed may still land", "release "+name+" coins")
		})
	}
	t.Run("every send refused", func(t *testing.T) {
		fixture := newOutboundFixture(t)
		_, runID := fixture.heldConsolidation(t,
			&scriptedNode{outcome: SendRejected, err: errors.New("bad-txns")}, &stubFees{rate: 10})
		if err := release(t, fixture, runID); err != nil {
			t.Fatalf("coins whose every send was refused were kept: %v", err)
		}
	})
	t.Run("a coin spent elsewhere", func(t *testing.T) {
		fixture := newOutboundFixture(t)
		_, runID := fixture.heldConsolidation(t,
			&scriptedNode{outcome: SendAccepted}, &stubFees{rate: 10})
		fixture.observeSpend(t, strings.Repeat("9e", 32), []string{fixture.reservedCoins(t)[0].outpoint})
		if err := release(t, fixture, runID); err != nil {
			t.Fatalf("coins of a consolidation that can no longer land were kept: %v", err)
		}
	})
}

// The interrupted send may have gone out, so a refusal of the resend is the resend's alone.
func TestARecoveredSendIsNeverRecordedAsRefused(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	fixture.fundDeposit(t, 22, strings.Repeat("b2", 32), 0, 600_000)
	ctx := context.Background()
	worker := fixture.sweepWorker(t,
		&scriptedNode{outcome: SendRejected, err: errors.New("mempool min fee not met")}, &stubFees{rate: 10})
	if err := worker.OpenSweep(ctx, fixture.sweepNetwork(), fixture.sweepSettings()); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	run, err := fixture.store.ClaimSweep(ctx, "sweep-worker", []uuid.UUID{fixture.blockchainID}, time.Hour)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	prepared, err := fixture.store.PrepareSweep(ctx, *run, fixture.sweepSigner(t), 10, SweepPolicy{
		MinimumSweepSat: 10_000, CoinLeaseDuration: time.Hour, ProviderID: "bitcoin-core",
	})
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	fixture.lapseSweepLease(t, run.ID)

	if err := worker.SweepNext(ctx, fixture.sweepSettings()); !errors.Is(err, ErrSweepNotSent) {
		t.Fatalf("the resend returned %v, want the node's refusal", err)
	}
	if got := fixture.scalar(t, `
		SELECT string_agg(status, ',' ORDER BY started_at, id) FROM bitcoin_sweep_broadcast_attempts
		 WHERE run_id = ?`, run.ID); got != "ambiguous,rejected" {
		t.Fatalf("attempts = %s, want the interrupted one ambiguous and the refused resend its own", got)
	}
	if got := fixture.scalar(t, `SELECT status FROM bitcoin_sweep_broadcast_attempts WHERE id = ?`,
		prepared.AttemptID); got != "ambiguous" {
		t.Fatalf("the recovered attempt is %s, want ambiguous", got)
	}
}

// Linking at detection is what lets the credit post, so a run mid-resend or awaiting adoption links too.
func TestAConsolidationDetectedWhileItsRunIsSigningIsLinked(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	node := &scriptedNode{outcome: SendAmbiguous, err: errors.New("connection reset")}
	worker, runID := fixture.heldConsolidation(t, node, &stubFees{rate: 10})
	fixture.observeDetected(t, fixture.scalar(t, `SELECT txid FROM bitcoin_sweep_intents WHERE run_id = ?`, runID))
	if err := worker.LinkSweeps(context.Background(), fixture.sweepSettings()); err != nil {
		t.Fatalf("link: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT (SELECT status FROM bitcoin_sweep_runs WHERE id = ?) || '/' ||
		       (SELECT count(*) FROM bitcoin_sweep_transaction_links WHERE run_id = ? AND is_treasury)`,
		runID, runID); got != "signing/1" {
		t.Fatalf("run/treasury links = %s, want signing/1", got)
	}
}

// A run out of attempts that holds no coins gives the network's only slot back.
func TestAnExhaustedRunWithoutCoinsGivesTheSlotBack(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"queued", "signing"} {
		t.Run(state, func(t *testing.T) {
			fixture := newOutboundFixture(t)
			fixture.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
			worker := fixture.sweepWorker(t, &scriptedNode{outcome: SendAccepted}, &stubFees{rate: 10})
			ctx := context.Background()
			if err := worker.OpenSweep(ctx, fixture.sweepNetwork(), fixture.sweepSettings()); err != nil {
				t.Fatalf("open a sweep: %v", err)
			}
			if state == "signing" {
				// A worker that died between its claim and the coins: nothing else can claim it at its budget.
				run, err := fixture.store.ClaimSweep(ctx, "sweep-worker", []uuid.UUID{fixture.blockchainID}, time.Hour)
				if err != nil {
					t.Fatalf("claim: %v", err)
				}
				fixture.lapseSweepLease(t, run.ID)
			}
			mustExec(t, fixture.db, `
				UPDATE bitcoin_sweep_runs SET attempt_count = max_attempts WHERE blockchain_id = ?`, fixture.blockchainID)
			if err := worker.OpenSweep(ctx, fixture.sweepNetwork(), fixture.sweepSettings()); err != nil {
				t.Fatalf("reopen: %v", err)
			}
			if err := worker.SweepNext(ctx, fixture.sweepSettings()); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			if got := fixture.scalar(t, `
				SELECT string_agg(status || ':' || COALESCE(failure_code, '-'), ',' ORDER BY created_at)
				  FROM bitcoin_sweep_runs WHERE blockchain_id = ?`, fixture.blockchainID); got != "failed:attempts_exhausted,broadcast:-" {
				t.Fatalf("runs = %s, want the exhausted one retired and a new one sent", got)
			}
		})
	}
}

// Queued, signing and broadcast can each hold the network's only slot, so each one is alerted.
func TestEveryStateAConsolidationCanStallInIsAlerted(t *testing.T) {
	t.Parallel()
	body, err := os.ReadFile("../../../deploy/alert-rules.yml")
	if err != nil {
		t.Fatalf("read the alert rules: %v", err)
	}
	var rules struct {
		Groups []struct {
			Rules []struct {
				Expr string `yaml:"expr"`
			} `yaml:"rules"`
		} `yaml:"groups"`
	}
	if err := yaml.Unmarshal(body, &rules); err != nil {
		t.Fatalf("parse the alert rules: %v", err)
	}
	matcher := regexp.MustCompile(`fiatless_bitcoin_sweep_runs\{status=~?"([^"]*)"\}`)
	alerted := map[string]bool{}
	for _, group := range rules.Groups {
		for _, rule := range group.Rules {
			for _, match := range matcher.FindAllStringSubmatch(rule.Expr, -1) {
				for _, status := range strings.Split(match[1], "|") {
					alerted[status] = true
				}
			}
		}
	}
	for _, status := range []string{"queued", "signing", "broadcast"} {
		if !alerted[status] {
			t.Errorf("no alert rule covers a Bitcoin consolidation run stuck in %s", status)
		}
	}
}
