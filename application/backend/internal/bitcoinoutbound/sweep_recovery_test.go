package bitcoinoutbound

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// probeNode answers a send and, while it is inside the call, reads back what the
// database already knows. It is how "recorded BEFORE the send" is proved rather
// than asserted: by the time a node has the bytes, the durable evidence either
// exists or it does not.
type probeNode struct {
	db           *gorm.DB
	wire         []byte
	calls        int
	intentsBytes int64
	openAttempts int64
}

func (n *probeNode) SendRaw(_ context.Context, wire []byte) (SendOutcome, string, error) {
	n.calls++
	n.wire = append([]byte(nil), wire...)
	_ = n.db.Raw(`
		SELECT count(*) FROM bitcoin_sweep_intents
		 WHERE signed_transaction_bytes IS NOT NULL`).Row().Scan(&n.intentsBytes)
	_ = n.db.Raw(`
		SELECT count(*) FROM bitcoin_sweep_broadcast_attempts
		 WHERE status = 'started'`).Row().Scan(&n.openAttempts)
	return SendAccepted, "node-1", nil
}

// lapseSweepLease ends the run's lease. Both timestamps move: the CHECK requires
// expiry to be after acquisition, so backdating only the expiry describes a lease
// that ended before it began.
func (f *outboundFixture) lapseSweepLease(t *testing.T, runID uuid.UUID) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE bitcoin_sweep_runs
		   SET lease_acquired_at = clock_timestamp() - interval '2 minutes',
		       lease_expires_at = clock_timestamp() - interval '1 minute'
		 WHERE id = ?`, runID)
}

// consumeSweepReservation is what canonical ingestion does when it sees the
// consolidation's inputs spent: the coins go, the reservation is consumed, and
// the pointer from coin to reservation is cleared.
func (f *outboundFixture) consumeSweepReservation(t *testing.T, txID string) {
	t.Helper()
	reservationID := f.scalar(t, `
		SELECT reservation_id::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, f.blockchainID)
	mustExec(t, f.db, `
		UPDATE bitcoin_utxos
		   SET status = 'spent', reserved_by_reservation_id = NULL,
		       spent_by_txid = ?, spent_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE reserved_by_reservation_id = ?::uuid`, txID, reservationID)
	mustExec(t, f.db, `
		UPDATE bitcoin_utxo_reservations
		   SET status = 'consumed', terminal_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ?::uuid`, reservationID)
}

// TestAConsolidationRecordsItsBytesAndItsAttemptBeforeSending is the first half
// of audit finding P0.7.
//
// The lane used to broadcast and only then write anything. The intent recorded
// the transaction's shape but not its bytes, and nothing recorded that a send
// had been attempted at all — so a crash left two indistinguishable states,
// "signed, never offered" and "offered, answer unknown", of which only the
// second can be finished by re-sending.
func TestAConsolidationRecordsItsBytesAndItsAttemptBeforeSending(t *testing.T) {
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	fixture.fundDeposit(t, 22, "0x"+strings.Repeat("b2", 32), 0, 600_000)

	settings := fixture.sweepSettings()
	node := &probeNode{db: fixture.db}
	worker := fixture.sweepWorker(t, node, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	if err := worker.SweepNext(context.Background(), settings); err != nil {
		t.Fatalf("run the sweep: %v", err)
	}

	if node.calls != 1 {
		t.Fatalf("the node was called %d times, want 1", node.calls)
	}
	// THE POINT. Both facts were already durable when the bytes reached the node.
	if node.intentsBytes != 1 {
		t.Fatalf("%d consolidation intents held their exact bytes when the node was called, want 1",
			node.intentsBytes)
	}
	if node.openAttempts != 1 {
		t.Fatalf("%d send attempts were open when the node was called, want 1",
			node.openAttempts)
	}
	// The persisted bytes are the ones that were sent, not a re-encoding.
	stored := fixture.sweepWire(t)
	if !bytes.Equal(stored, node.wire) {
		t.Fatal("the bytes on the intent are not the bytes the node received")
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_sweep_broadcast_attempts`); got != "accepted" {
		t.Fatalf("attempt is %q after an accepted send, want accepted", got)
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "broadcast" {
		t.Fatalf("run status = %q, want broadcast", got)
	}
}

func (f *outboundFixture) sweepWire(t *testing.T) []byte {
	t.Helper()
	var wire []byte
	if err := f.db.Raw(`
		SELECT signed_transaction_bytes FROM bitcoin_sweep_intents
		 WHERE blockchain_id = ?`, f.blockchainID).Row().Scan(&wire); err != nil {
		t.Fatalf("read the persisted consolidation bytes: %v", err)
	}
	return wire
}

// TestACrashedConsolidationSendIsAdoptedFromTheChain is the money half of
// P0.7.
//
// A crash between send and record left the run in `signing`. When the
// transaction then confirmed, canonical ingestion consumed its coins — and after
// that the run could not be rebuilt: a re-signing is refused over a non-active
// reservation, and both LinkSweepTransaction and SettleSweep require
// `broadcast`.
//
// The consequence is not a delay. The confirmation worker materialises effects
// exactly once and admits the treasury credit only if a link already names that
// address, so the depositor addresses are debited and nothing is credited back —
// the project's ledger silently short by the whole swept amount.
func TestACrashedConsolidationSendIsAdoptedFromTheChain(t *testing.T) {
	fixture := newOutboundFixture(t)
	first, firstAddress := fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	_, secondAddress := fixture.fundDeposit(t, 22, "0x"+strings.Repeat("b2", 32), 0, 600_000)
	_ = first

	settings := fixture.sweepSettings()
	// The node REFUSES, the way bitcoind answers for a transaction it already has
	// in a block (-27). Re-sending is therefore no route out at all, which leaves
	// adoption as the only one — and lets this test tell the two apart.
	node := &stubNode{outcome: SendRejected,
		err: errors.New("transaction already in block chain")}
	worker := fixture.sweepWorker(t, node, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	run, err := fixture.store.ClaimSweep(
		context.Background(), "sweep-worker", []uuid.UUID{fixture.blockchainID}, time.Hour)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	prepared, err := fixture.store.PrepareSweep(
		context.Background(), *run, fixture.sweepSigner(t), 10, SweepPolicy{
			MinimumSweepSat: settings.MinimumSweepSat, CoinLeaseDuration: time.Hour,
			ProviderID: "bitcoin-core",
		})
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	// The crash is the absence of a SendSweep call. The attempt stays open.
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_sweep_broadcast_attempts WHERE id = ?
	`, prepared.AttemptID); got != "started" {
		t.Fatalf("attempt is %q after a crash, want started", got)
	}
	fixture.lapseSweepLease(t, run.ID)

	// The transaction the dead worker sent is on chain, and its coins are gone.
	fixture.observeDetected(t, prepared.TxID)
	fixture.consumeSweepReservation(t, prepared.TxID)

	// Nothing can re-sign it: the coins are consumed, which is exactly why
	// re-signing is not a recovery on this lane.
	reclaimed, err := fixture.store.ClaimSweep(
		context.Background(), "sweep-worker-2", []uuid.UUID{fixture.blockchainID}, time.Hour)
	if err != nil {
		t.Fatalf("re-claim: %v", err)
	}
	if _, err := fixture.store.PrepareSweep(
		context.Background(), *reclaimed, fixture.sweepSigner(t), 20, SweepPolicy{
			MinimumSweepSat: settings.MinimumSweepSat, CoinLeaseDuration: time.Hour,
			ProviderID: "bitcoin-core",
		}); err == nil {
		t.Fatal("a consolidation whose coins are already spent signed a second transaction")
	}
	fixture.lapseSweepLease(t, run.ID)

	// Through the worker, because an adoption nothing calls looks exactly like a
	// lane with nothing to adopt.
	if err := worker.SweepNext(context.Background(), settings); err != nil {
		t.Fatalf("adopt the landed consolidation: %v", err)
	}
	if node.calls != 0 {
		t.Fatalf("the node was called %d times for a transaction already on chain", node.calls)
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "broadcast" {
		t.Fatalf("run status = %q after adoption, want broadcast", got)
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_sweep_broadcast_attempts WHERE id = ?
	`, prepared.AttemptID); got != "accepted" {
		t.Fatalf("the stranded attempt is %q, want accepted", got)
	}

	// THE TREASURY CREDIT. Without this link the confirmation worker skips it and
	// there is no second pass.
	if err := worker.LinkSweeps(context.Background(), settings); err != nil {
		t.Fatalf("link the adopted consolidation: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_sweep_transaction_links WHERE is_treasury`); got != "1" {
		t.Fatalf("%s treasury links, want exactly 1", got)
	}
	if got := fixture.scalar(t, `
		SELECT address FROM bitcoin_sweep_transaction_links WHERE is_treasury`); got != fixture.treasury {
		t.Fatalf("credited %q, want the treasury %q", got, fixture.treasury)
	}
	sources := fixture.scalar(t, `
		SELECT string_agg(address, ',' ORDER BY address)
		  FROM bitcoin_sweep_transaction_links WHERE NOT is_treasury`)
	for _, want := range []string{firstAddress, secondAddress} {
		if !strings.Contains(sources, want) {
			t.Fatalf("swept address %s is not linked (got %s)", want, sources)
		}
	}
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM project_chain_transaction_roles
		 WHERE blockchain_id = ? AND role = 'sweep'`, fixture.blockchainID); got != "1" {
		t.Fatalf("%s sweep visibility roles, want 1", got)
	}

	if err := worker.SettleSweeps(context.Background(), settings); err != nil {
		t.Fatalf("settle the adopted consolidation: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "confirmed" {
		t.Fatalf("run status = %q, want confirmed", got)
	}
	// One consolidation transaction, not two. Adoption is never a second spend.
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_sweep_intents WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "1" {
		t.Fatalf("%s signed consolidations for one run", got)
	}
}

// TestACrashedConsolidationResendsItsExactBytes is the other exit from the same
// crash: nothing landed, so the bytes may still be in the air. They are sent
// again UNCHANGED — re-signing would produce a second valid transaction over the
// same coins, and on Bitcoin both stay valid until one confirms.
func TestACrashedConsolidationResendsItsExactBytes(t *testing.T) {
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	fixture.fundDeposit(t, 22, "0x"+strings.Repeat("b2", 32), 0, 600_000)

	settings := fixture.sweepSettings()
	node := &probeNode{db: fixture.db}
	worker := fixture.sweepWorker(t, node, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	run, err := fixture.store.ClaimSweep(
		context.Background(), "sweep-worker", []uuid.UUID{fixture.blockchainID}, time.Hour)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	prepared, err := fixture.store.PrepareSweep(
		context.Background(), *run, fixture.sweepSigner(t), 10, SweepPolicy{
			MinimumSweepSat: settings.MinimumSweepSat, CoinLeaseDuration: time.Hour,
			ProviderID: "bitcoin-core",
		})
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	fixture.lapseSweepLease(t, run.ID)

	if err := worker.SweepNext(context.Background(), settings); err != nil {
		t.Fatalf("recover the stranded consolidation send: %v", err)
	}
	if node.calls != 1 {
		t.Fatalf("the node was called %d times during recovery, want 1", node.calls)
	}
	if !bytes.Equal(node.wire, prepared.SignedBytes()) {
		t.Fatal("the recovery sent bytes other than the ones that were signed")
	}
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_sweep_intents WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "1" {
		t.Fatalf("%s consolidations were signed; recovery re-signed instead of re-sending", got)
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "broadcast" {
		t.Fatalf("run status = %q after recovery, want broadcast", got)
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_sweep_broadcast_attempts WHERE id = ?
	`, prepared.AttemptID); got != "accepted" {
		t.Fatalf("the recovered attempt is %q, want accepted", got)
	}
}

// TestARefusedConsolidationRecordsItsRefusal. The run keeps its coins and stays
// in `signing`, which is the safe state — but the refusal is now durable, so
// "offered and refused" is distinguishable from "never offered".
func TestARefusedConsolidationRecordsItsRefusal(t *testing.T) {
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	fixture.fundDeposit(t, 22, "0x"+strings.Repeat("b2", 32), 0, 600_000)

	settings := fixture.sweepSettings()
	node := &stubNode{outcome: SendRejected, err: errors.New("min relay fee not met")}
	worker := fixture.sweepWorker(t, node, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	err := worker.SweepNext(context.Background(), settings)
	if !errors.Is(err, ErrSweepNotSent) {
		t.Fatalf("a rejected consolidation returned %v, want ErrSweepNotSent", err)
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_sweep_broadcast_attempts`); got != "rejected" {
		t.Fatalf("attempt is %q, want rejected", got)
	}
	if got := fixture.scalar(t, `
		SELECT safe_error_code FROM bitcoin_sweep_broadcast_attempts`); got != "node_rejected" {
		t.Fatalf("attempt recorded %q, want node_rejected", got)
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "signing" {
		t.Fatalf("run status = %q; a refused consolidation must keep its coins", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_utxos
		 WHERE blockchain_id = ? AND status = 'reserved'`, fixture.blockchainID); got != "2" {
		t.Fatalf("%s coins still held after a rejected consolidation, want 2", got)
	}
}

// TestTheSweepAttemptTableIsWritableByTheRuntimeRole. A table with no grant is a
// lane that fails at its first send in production and passes every test, because
// tests connect as an owner. This deployment has shipped that exact defect
// before.
func TestTheSweepAttemptTableIsWritableByTheRuntimeRole(t *testing.T) {
	fixture := newOutboundFixture(t)
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole,
		func(runtime *gorm.DB) {
			for privilege, want := range map[string]bool{
				"SELECT": true, "INSERT": true, "UPDATE": true, "DELETE": false,
			} {
				var granted bool
				if err := runtime.Raw(`
					SELECT has_table_privilege(
						'fiatless_runtime', 'public.bitcoin_sweep_broadcast_attempts', ?)
				`, privilege).Row().Scan(&granted); err != nil {
					t.Fatalf("read %s privilege: %v", privilege, err)
				}
				if granted != want {
					t.Fatalf("fiatless_runtime %s on bitcoin_sweep_broadcast_attempts = %v, want %v",
						privilege, granted, want)
				}
			}
			// And the new intent columns, which a table-level grant covers but a
			// column-level one would not.
			var granted bool
			if err := runtime.Raw(`
				SELECT has_column_privilege(
					'fiatless_runtime', 'public.bitcoin_sweep_intents',
					'signed_transaction_bytes', 'INSERT')
			`).Row().Scan(&granted); err != nil {
				t.Fatalf("read the signed-bytes column privilege: %v", err)
			}
			if !granted {
				t.Fatal("fiatless_runtime cannot insert the consolidation's signed bytes")
			}
		})
}
