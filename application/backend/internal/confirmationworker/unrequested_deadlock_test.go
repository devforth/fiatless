package confirmationworker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The stored transaction at position decoded again, as a history page or the scanner after a rewind re-imports it.
func (f tronUnrequested) reobserve(
	t *testing.T, position int64, from string, observation chaintron.Observation,
) canonical.Transaction {
	t.Helper()
	var blockID uuid.UUID
	var blockHash string
	if err := f.db.Raw(`SELECT id, block_hash FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
		f.blockchainID, position).Row().Scan(&blockID, &blockHash); err != nil {
		t.Fatalf("load block %d: %v", position, err)
	}
	observation.TxHash, observation.BlockHash, observation.BlockNumber = fmt.Sprintf("%064x", position+0x7a),
		blockHash, uint64(position)
	observation.From, observation.Succeeded = from, true
	if observation.FeeSun == "" {
		observation.FeeSun = "0"
	}
	decoded, err := f.decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	transaction, err := scan.CanonicalTransaction(decoded, &blockID, &eventTime, blockHash)
	if err != nil {
		t.Fatal(err)
	}
	return transaction
}

// A re-import inside tx at the finality the stored payment has: it locks the payment FOR UPDATE and changes nothing.
func (f tronUnrequested) rewriteIn(tx *gorm.DB, transaction canonical.Transaction) error {
	writer, err := canonical.NewWriter(tx)
	if err != nil {
		return err
	}
	_, err = writer.WriteTx(context.Background(), tx, canonical.Batch{
		BlockchainID: f.blockchainID, AllowlistRevision: 1, Source: models.ChainEventSourceNode,
		Provider: "writer-race:test", Status: models.ChainEventStatusCanonical,
		Finality: models.ChainFinalityConfirmed, ObservedAt: time.Now().UTC().Truncate(time.Microsecond),
		ObservationMeta: []byte(`{"rpc":"writer-race"}`), Transactions: []canonical.Transaction{transaction},
	})
	return err
}

// The door paused once, right after the first statement match accepts, until release.
type doorPause struct {
	match           func(sql string) bool
	reached, resume chan struct{}
	once            sync.Once
	release         func()
}

func pauseAfter(t *testing.T, match func(sql string) bool) *doorPause {
	pause := &doorPause{match: match, reached: make(chan struct{}), resume: make(chan struct{})}
	pause.release = sync.OnceFunc(func() { close(pause.resume) })
	t.Cleanup(pause.release)
	return pause
}

// The accept's first hold of the payments, before its naming lock.
func firstHold(sql string) bool {
	return strings.HasSuffix(strings.TrimSpace(sql), "FOR KEY SHARE OF payment")
}

func namingLock(sql string) bool {
	return strings.Contains(sql, "pg_advisory_xact_lock(unrequested_arrival_naming_key")
}

// The door's statements as gorm runs them.
type doorWatch struct {
	logger.Interface
	pauses []*doorPause
}

// Kept on any session's level change, or the watch would be unwrapped.
func (w *doorWatch) LogMode(logger.LogLevel) logger.Interface { return w }

func (w *doorWatch) Trace(_ context.Context, _ time.Time, fc func() (string, int64), err error) {
	if err != nil {
		return
	}
	sql, _ := fc()
	for _, pause := range w.pauses {
		if pause.match(sql) {
			pause.once.Do(func() {
				close(pause.reached)
				<-pause.resume
			})
		}
	}
}

func deadlocked(err error) bool {
	var refusal *pgconn.PgError
	return errors.As(err, &refusal) && refusal.Code == "40P01"
}

type acceptOutcome struct {
	resolved ops.ResolvedArrival
	decided  bool
	err      error
}

// The 10 the operator saw at t1, accepted on its own connection; pauses, if any, hold it between statements.
func (f tronUnrequested) acceptTen(t *testing.T, pauses ...*doorPause) <-chan acceptOutcome {
	t.Helper()
	incident, amount, review := f.look(t, "t1")
	door := runtimeConnection(t, f.db).Session(&gorm.Session{Logger: &doorWatch{Interface: logger.Discard,
		pauses: pauses}})
	done := make(chan acceptOutcome, 1)
	go func() {
		resolved, decided, err := ops.ResolveArrival(context.Background(), door, ops.ResolveArrivalRequest{
			IncidentID: incident, Outcome: ops.ArrivalAccept, ExpectedAmount: amount, Review: review,
			Operator: "operator:alice", Reason: "TRX for USDT"})
		done <- acceptOutcome{resolved, decided, err}
	}()
	return done
}

func reach(t *testing.T, pause *doorPause, done <-chan acceptOutcome) {
	t.Helper()
	select {
	case <-pause.reached:
	case outcome := <-done:
		t.Fatalf("the accept returned %+v before its pause", outcome)
	case <-time.After(20 * time.Second):
		t.Fatal("the accept never reached its pause")
	}
}

func outcomeOf(t *testing.T, done <-chan acceptOutcome) acceptOutcome {
	t.Helper()
	select {
	case outcome := <-done:
		if deadlocked(outcome.err) {
			t.Fatalf("the accept was a deadlock victim: %v", outcome.err)
		}
		return outcome
	case <-time.After(60 * time.Second):
		t.Fatal("the accept never returned")
	}
	return acceptOutcome{}
}

// What the write (held) does once the accept is where the test wants it: a new payment at the address, committed.
func (f tronUnrequested) payAgainIn(held *gorm.DB, payment canonical.Transaction) error {
	if err := f.writeIn(held, payment); err != nil {
		return fmt.Errorf("the write's payment at the address: %w (a deadlock victim: %v)", err, deadlocked(err))
	}
	return held.Commit().Error
}

// R19B-M6: a write re-importing a payment held it FOR UPDATE; the accept took its naming lock and waited for the
// payment; the write's next payment at the address waited for the naming lock: 40P01, the accept the victim. The
// accept holds the payments first now, as the write does, and waits for that one holding nothing the write needs.
func TestAnAcceptWaitsForAPaymentAWriteHoldsBeforeItsNamingLock(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	f.confirm(t, 100, f.stranger, trxTransfer(f.addresses["t1"], "10000000"))
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	if err := f.rewriteIn(held, f.reobserve(t, 100, f.stranger, trxTransfer(f.addresses["t1"], "10000000"))); err != nil {
		t.Fatalf("re-import the payment: %v", err)
	}
	done := f.acceptTen(t)
	waitForBlockedSession(t, f.db)
	if err := f.payAgainIn(held, f.observe(t, 101, f.stranger, trxTransfer(f.addresses["t1"], "3000000"))); err != nil {
		t.Fatal(err)
	}
	// The 3 still confirms: what was undecided is the 10.
	if outcome := outcomeOf(t, done); outcome.err != nil || !outcome.decided || outcome.resolved.Amount != "10" {
		t.Fatalf("the accept = %+v, decided %v, %v; want the 10 accepted", outcome.resolved, outcome.decided,
			outcome.err)
	}
}

// A payment arriving at the address while the accept waits for its naming lock, and a write re-importing it: the
// accept never waits for it under that lock, whichever side reaches the other first. It refuses by name instead.
func TestAPaymentArrivingWhileAnAcceptWaitsMakesNoDeadlockVictim(t *testing.T) {
	t.Parallel()
	for _, writeWaitsFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("the write waits first %v", writeWaitsFirst), func(t *testing.T) {
			f := seedTronUnrequested(t)
			f.confirm(t, 100, f.stranger, trxTransfer(f.addresses["t1"], "10000000"))
			held := runtimeConnection(t, f.db).Begin()
			t.Cleanup(func() { held.Rollback() })
			first, named := pauseAfter(t, firstHold), pauseAfter(t, namingLock)
			pauses := []*doorPause{first}
			if writeWaitsFirst {
				pauses = append(pauses, named)
			}
			done := f.acceptTen(t, pauses...)
			reach(t, first, done)
			f.write(t, 101, f.stranger, trxTransfer(f.addresses["t1"], "2000000"))
			if err := f.writeIn(held, f.reobserve(t, 101, f.stranger, trxTransfer(f.addresses["t1"], "2000000"))); err != nil {
				t.Fatalf("re-import the payment that arrived: %v", err)
			}
			first.release()
			payment := f.observe(t, 102, f.stranger, trxTransfer(f.addresses["t1"], "3000000"))
			if writeWaitsFirst {
				reach(t, named, done)
				paid := make(chan error, 1)
				go func() { paid <- f.payAgainIn(held, payment) }()
				waitForBlockedSession(t, f.db)
				named.release()
				if err := <-paid; err != nil {
					t.Fatal(err)
				}
			} else {
				// The accept refuses, or (waiting under its naming lock) blocks: either way the write goes on.
				for met, deadline := false, time.Now().Add(20*time.Second); !met; {
					var waiting int64
					if err := f.db.Raw(`
						SELECT count(*) FROM pg_locks AS lock JOIN pg_stat_activity AS session ON session.pid = lock.pid
						 WHERE NOT lock.granted AND session.datname = current_database()`).Row().Scan(&waiting); err != nil {
						t.Fatal(err)
					}
					if met = waiting > 0 || len(done) > 0; !met && time.Now().After(deadline) {
						t.Fatal("the accept neither returned nor waited")
					}
					time.Sleep(20 * time.Millisecond)
				}
				if err := f.payAgainIn(held, payment); err != nil {
					t.Fatal(err)
				}
			}
			outcome := outcomeOf(t, done)
			requireArrivalRefusal(t, outcome.err, ops.ArrivalChanged)
			if !strings.Contains(outcome.err.Error(), "a payment arrived at the address while the decision waited") ||
				!strings.Contains(outcome.err.Error(), "run the decision again") {
				t.Fatalf("the refusal %q names neither the payment nor the next step", outcome.err)
			}
			if got := f.incidents(t); len(got) != 1 || got[0] != "customer-t1 trx 10 open" {
				t.Fatalf("incidents = %q, want the 10 still open", got)
			}
		})
	}
}

// The payment door's naming lock, every address's key of the asset.
func paymentNamingLock(sql string) bool {
	return strings.Contains(sql, "pg_advisory_xact_lock(naming.key)")
}

// The payment's 10 the operator reviewed at t1, accepted through the payment door as acceptTen accepts it.
func (f tronUnrequested) acceptPaymentTen(t *testing.T, paid uuid.UUID, pauses ...*doorPause) <-chan acceptOutcome {
	t.Helper()
	seen, err := ops.ReviewPaymentArrivals(t.Context(), runtimeConnection(t, f.db), paid)
	if err != nil || len(seen.Arrivals) != 1 || seen.Arrivals[0].Incidents != 1 || seen.Arrivals[0].Amount != "10" {
		t.Fatalf("the review = %+v, %v; want t1's 10", seen, err)
	}
	door := runtimeConnection(t, f.db).Session(&gorm.Session{Logger: &doorWatch{Interface: logger.Discard,
		pauses: pauses}})
	done := make(chan acceptOutcome, 1)
	go func() {
		_, decided, err := ops.ResolvePaymentArrivals(context.Background(), door, ops.ResolvePaymentArrivalsRequest{
			TransactionID: paid, ChainAssetID: seen.Arrivals[0].ChainAssetID, Outcome: ops.ArrivalAccept, ExpectedIncidents: 1,
			ExpectedAmount: "10", Review: seen.Arrivals[0].Review, Operator: "operator:alice", Reason: "TRX for USDT"})
		done <- acceptOutcome{decided: decided, err: err}
	}()
	return done
}

// R19B-M6 against the payment door: it holds the payments before its naming lock and what arrived meanwhile with
// NOWAIT, so a write re-importing a payment that arrived while it waited is never a deadlock victim, nor is the door.
func TestAPaymentArrivingWhileThePaymentDoorWaitsMakesNoDeadlockVictim(t *testing.T) {
	t.Parallel()
	for _, writeWaitsFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("the write waits first %v", writeWaitsFirst), func(t *testing.T) {
			f := seedTronUnrequested(t)
			paid := f.confirm(t, 100, f.stranger, trxTransfer(f.addresses["t1"], "10000000"))
			held := runtimeConnection(t, f.db).Begin()
			t.Cleanup(func() { held.Rollback() })
			first, named := pauseAfter(t, firstHold), pauseAfter(t, paymentNamingLock)
			pauses := []*doorPause{first}
			if writeWaitsFirst {
				pauses = append(pauses, named)
			}
			done := f.acceptPaymentTen(t, paid, pauses...)
			reach(t, first, done)
			// Holding the payments, the door holds no naming lock yet: the next write at the address does not wait.
			if naming := f.scalarText(t, `
				SELECT count(*)::text FROM pg_locks
				 WHERE locktype = 'advisory' AND granted
				   AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`); naming != "0" {
				t.Fatalf("the door holds %s advisory locks while it waits for the payments, want none: a write paying "+
					"one of the addresses would wait for its naming lock", naming)
			}
			f.write(t, 101, f.stranger, trxTransfer(f.addresses["t1"], "2000000"))
			if err := f.writeIn(held, f.reobserve(t, 101, f.stranger, trxTransfer(f.addresses["t1"], "2000000"))); err != nil {
				t.Fatalf("re-import the payment that arrived: %v", err)
			}
			first.release()
			payment := f.observe(t, 102, f.stranger, trxTransfer(f.addresses["t1"], "3000000"))
			if writeWaitsFirst {
				reach(t, named, done)
				paidAgain := make(chan error, 1)
				go func() { paidAgain <- f.payAgainIn(held, payment) }()
				waitForBlockedSession(t, f.db)
				named.release()
				if err := <-paidAgain; err != nil {
					t.Fatal(err)
				}
			} else {
				// The door refuses, or (waiting under its naming lock) blocks: either way the write goes on.
				for met, deadline := false, time.Now().Add(20*time.Second); !met; {
					if met = blockedSessions(t, f.db) > 0 || len(done) > 0; !met && time.Now().After(deadline) {
						t.Fatal("the door neither returned nor waited")
					}
					time.Sleep(20 * time.Millisecond)
				}
				if err := f.payAgainIn(held, payment); err != nil {
					t.Fatal(err)
				}
			}
			outcome := outcomeOf(t, done)
			requireArrivalRefusal(t, outcome.err, ops.ArrivalChanged)
			if !strings.Contains(outcome.err.Error(), "a payment arrived at one of the addresses while the decision "+
				"waited") || !strings.Contains(outcome.err.Error(), "run the decision again") {
				t.Fatalf("the refusal %q names neither the payment nor the next step", outcome.err)
			}
			if got := f.incidents(t); len(got) != 1 || got[0] != "customer-t1 trx 10 open" {
				t.Fatalf("incidents = %q, want the 10 still open", got)
			}
		})
	}
}
