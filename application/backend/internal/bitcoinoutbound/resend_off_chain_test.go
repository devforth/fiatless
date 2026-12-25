package bitcoinoutbound

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A payout of two versions, the dearer recorded one in a block a reorg took: unsettled, or settled first.
func reorgedBitcoinPayout(t *testing.T, settled bool) (f *outboundFixture, first, second PreparedTransaction) {
	t.Helper()
	f = newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	first, second = f.twoVersions(t)
	if !settled {
		if err := f.rewind(t, f.detectedIn(t, 20, second.TxID)); err != nil {
			t.Fatal(err)
		}
		return f, first, second
	}
	f.observeSpend(t, second.TxID, []string{nonPalindromicTxID + ":0"})
	f.settleAsRuntime(t)
	if err := f.rewind(t, uuid.MustParse(f.scalar(t, `SELECT id::text FROM chain_transactions WHERE tx_hash = ?`,
		second.TxID))); err != nil {
		t.Fatal(err)
	}
	return f, first, second
}

// The reorged payout's rows a resend must not touch: the payout itself, its sends, its versions and the ledger.
func (f *outboundFixture) writtenRows(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `
		SELECT (SELECT w::text FROM withdrawals AS w WHERE w.id = ?) ||
		       (SELECT count(*) FROM outbound_broadcast_attempts) || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents) || '/' || (SELECT count(*) FROM ledger_postings)`,
		f.withdrawalID)
}

// While nothing else is due, each cycle sends the recorded version of a payout a reorg took, byte for byte, and writes
// nothing; it stops once either version is on chain again.
func TestAReorgedBitcoinPayoutIsSentAgainByteForByte(t *testing.T) {
	t.Parallel()
	for name, settled := range map[string]bool{"broadcast": false, "confirmed": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, first, second := reorgedBitcoinPayout(t, settled)
			before := f.writtenRows(t)
			node := &wireNode{outcome: SendAccepted}
			f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) { f.cycles(t, worker, 2) })
			if len(node.wires) != 2 || !bytes.Equal(node.wires[0], second.Wire()) || !bytes.Equal(node.wires[1], second.Wire()) {
				t.Fatalf("two cycles sent %d wires, want the recorded version's bytes each time", len(node.wires))
			}
			if after := f.writtenRows(t); after != before {
				t.Fatalf("the resend wrote:\n%s\nwas\n%s", after, before)
			}
			f.detectedIn(t, 21, first.TxID)
			f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) { f.cycles(t, worker, 1) })
			if len(node.wires) != 2 {
				t.Fatal("the payout went out again beside its other version on chain")
			}
		})
	}
}

// Every cycle looks for them from the reverted transactions. On statistics from before the settled payouts, or on none,
// the read started from every payout's versions.
func TestTheBitcoinResendReadLeavesTheSettledPayoutsAlone(t *testing.T) {
	t.Parallel()
	const settled = 3000
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	sent := f.acceptedSend(t)
	f.observeSpend(t, sent.TxID, []string{nonPalindromicTxID + ":0"})
	f.settleAsRuntime(t)
	mustExec(t, f.db, `ANALYZE`)
	testutil.SettledCopies(t, f.db, f.withdrawalID, settled)
	if err := f.rewind(t, uuid.MustParse(f.scalar(t, `SELECT id::text FROM chain_transactions WHERE tx_hash = ?`,
		sent.TxID))); err != nil {
		t.Fatal(err)
	}
	tables := []string{"withdrawals", "signed_transaction_intents", "chain_transactions"}
	for _, statistics := range []string{"from before the payouts", "none"} {
		if statistics == "none" {
			mustExec(t, f.db, `SELECT count(pg_clear_relation_stats('public', relname::text)) FROM pg_class
				WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'i')`)
		}
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			store, err := NewStore(tx)
			if err != nil {
				return err
			}
			before := testutil.RowsRead(t, tx, tables...)
			payouts, err := store.offChainPayouts(t.Context(), []uuid.UUID{f.blockchainID})
			if err != nil {
				return err
			}
			read := testutil.RowsRead(t, tx, tables...) - before
			if len(payouts) != 1 || payouts[0].ID != f.withdrawalID || read > 40 {
				t.Errorf("statistics %s: %d payouts from %d rows, want the reorged one beside %d settled", statistics,
					len(payouts), read, settled)
			}
			// Read twice for every transaction that confirms.
			before = testutil.RowsRead(t, tx, tables...)
			var others int64
			if err := tx.Raw(`SELECT count(*) FROM ` + outbound.AnotherVersionLanded("md5('copy-t7')::uuid")).
				Row().Scan(&others); err != nil {
				return err
			}
			if read := testutil.RowsRead(t, tx, tables...) - before; others != 0 || read > 40 {
				t.Errorf("statistics %s: %d other versions of a settled payout from %d rows, want none beside %d settled",
					statistics, others, read, settled)
			}
			return nil
		}); err != nil {
			t.Fatalf("statistics %s: %v", statistics, err)
		}
	}
}

// The node's word changes nothing: a refusal is retried on the next cycle, and with no node the pass ends, the claims go on.
func TestTheNodesAnswerToAReorgedBitcoinPayoutChangesNothing(t *testing.T) {
	t.Parallel()
	for name, node := range map[string]*wireNode{
		"refused":     {outcome: SendRejected, err: errors.New("-26: min relay fee not met")},
		"unreachable": {outcome: SendAmbiguous, err: errors.New("dial tcp: connection refused")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _, second := reorgedBitcoinPayout(t, true)
			before := f.writtenRows(t)
			f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) {
				f.cycles(t, worker, 2)
				if err := worker.resendOffChain(t.Context()); (err != nil) != (name == "unreachable") {
					t.Fatalf("the pass over a node that %s it = %v", name, err)
				}
			})
			if len(node.wires) != 3 || !bytes.Equal(node.wires[2], second.Wire()) {
				t.Fatalf("three passes sent %d wires, want the same bytes each time", len(node.wires))
			}
			if after := f.writtenRows(t); after != before {
				t.Fatalf("the node's answer wrote:\n%s\nwas\n%s", after, before)
			}
		})
	}
}

func (f *outboundFixture) holdPayoutSends(t *testing.T) {
	t.Helper()
	auditID := uuid.New()
	mustExec(t, f.db, `INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata,
		occurred_at) VALUES (?, 'admin_user', 'cli:alice', 'payout_sends.held', 'payout_send_holds', 'singleton', '{}',
		now())`, auditID)
	mustExec(t, f.db, `INSERT INTO payout_send_holds (held_by, hold_reason, audit_event_id)
		VALUES ('cli:alice', 'a backup', ?)`, auditID)
}

func (f *outboundFixture) openRecoveryHold(t *testing.T) {
	t.Helper()
	opened, holdID := uuid.New(), uuid.New()
	mustExec(t, f.db, `INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata,
		occurred_at) VALUES (?, 'admin_user', 'cli:bob', 'recovery.opened', 'recovery_hold', ?, '{}', now())`,
		opened, holdID.String())
	mustExec(t, f.db, `INSERT INTO recovery_holds (id, cause, restored_through, opened_by, open_reason,
		open_audit_event_id) VALUES (?, 'declared', now() - interval '1 minute', 'cli:bob', 'a restore', ?)`,
		holdID, opened)
}

// What holds payouts back holds these too; a payout reported failed, and bytes that are not the signed ones, never go out.
func TestAReorgedBitcoinPayoutIsNotSent(t *testing.T) {
	t.Parallel()
	for name, hold := range map[string]func(*testing.T, *outboundFixture){
		"while an operator holds payout sends": func(t *testing.T, f *outboundFixture) { f.holdPayoutSends(t) },
		"while a recovery is open":             func(t *testing.T, f *outboundFixture) { f.openRecoveryHold(t) },
		"once it is reported failed": func(t *testing.T, f *outboundFixture) {
			f.observeSpend(t, foreignSpend, []string{nonPalindromicTxID + ":0"})
			if _, err := f.failSpent(t, true); err != nil {
				t.Fatal(err)
			}
		},
		"with other bytes than it signed": func(t *testing.T, f *outboundFixture) {
			testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
				mustExec(t, tx, `UPDATE signed_transaction_intents
					SET signed_transaction_bytes = signed_transaction_bytes || '\x00'::bytea`)
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _, _ := reorgedBitcoinPayout(t, false)
			hold(t, f)
			node := &wireNode{outcome: SendAccepted}
			f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) {
				if err := worker.resendOffChain(t.Context()); err != nil {
					t.Fatal(err)
				}
			})
			if len(node.wires) != 0 {
				t.Fatalf("it was sent %d times", len(node.wires))
			}
		})
	}
}

// A confirmed consolidation a reorg took goes out again each cycle, whatever the node answered the last time, under the
// payouts' holds; nothing is signed and nothing is written.
func TestAReorgedBitcoinConsolidationIsSentAsAPayoutIs(t *testing.T) {
	t.Parallel()
	refused, unreachable := errors.New("-26: min relay fee not met"), errors.New("dial tcp: connection refused")
	for name, sent := range map[string]struct {
		outcome SendOutcome
		err     error
		hold    func(*testing.T, *outboundFixture)
		wires   int
	}{
		"the node takes it":              {outcome: SendAccepted, wires: 2},
		"the node refuses it":            {outcome: SendRejected, err: refused, wires: 2},
		"the node does not answer":       {outcome: SendAmbiguous, err: unreachable, wires: 2},
		"an operator holds payout sends": {hold: func(t *testing.T, f *outboundFixture) { f.holdPayoutSends(t) }},
		"a recovery is open":             {hold: func(t *testing.T, f *outboundFixture) { f.openRecoveryHold(t) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newOutboundFixture(t)
			runID, txid := f.settledConsolidation(t)
			if err := f.rewind(t, uuid.MustParse(f.scalar(t, `SELECT id::text FROM chain_transactions WHERE tx_hash = ?`,
				txid))); err != nil {
				t.Fatal(err)
			}
			if sent.hold != nil {
				sent.hold(t, f)
			}
			written := func() string {
				return f.scalar(t, `
					SELECT run::text || (SELECT count(*) FROM bitcoin_sweep_broadcast_attempts) || '/' ||
					       (SELECT count(*) FROM bitcoin_sweep_intents) || '/' || (SELECT count(*) FROM ledger_postings)
					  FROM bitcoin_sweep_runs AS run WHERE id = ?`, runID)
			}
			before := written()
			node := &wireNode{outcome: sent.outcome, err: sent.err}
			f.asRuntime(t, node, &stubFees{rate: 40}, func(worker *Worker) { f.sweepCycles(t, worker, 2) })
			if len(node.wires) != sent.wires {
				t.Fatalf("two cycles sent it %d times, want %d", len(node.wires), sent.wires)
			}
			for _, wire := range node.wires {
				if got := f.scalar(t, `SELECT COALESCE(max(txid), 'none') FROM bitcoin_sweep_intents
					 WHERE signed_transaction_bytes = ?`, wire); got != txid {
					t.Fatalf("the lane sent the bytes of %s, want %s", got, txid)
				}
			}
			if after := written(); after != before {
				t.Fatalf("the resend wrote:\n%s\nwas\n%s", after, before)
			}
		})
	}
}

// Both run every cycle of the consolidation lane: on statistics from before the settled consolidations, or on none, each
// read the settled ones whole.
func TestTheConsolidationLaneLeavesTheSettledRunsAlone(t *testing.T) {
	t.Parallel()
	const settled = 500
	f := newOutboundFixture(t)
	runID, txid := f.settledConsolidation(t)
	mustExec(t, f.db, `ANALYZE`)
	const hash = `encode(sha256(convert_to('copy-' || i, 'UTF8')), 'hex')`
	for _, copied := range []struct{ table, key, own string }{
		{"chain_transactions", "tx_hash = @txid", `'id', md5('t' || i)::uuid, 'tx_hash', ` + hash},
		{"bitcoin_utxo_reservations", "id = (SELECT reservation_id FROM bitcoin_sweep_runs WHERE id = @run)",
			`'id', md5('r' || i)::uuid, 'reservation_token', md5('k' || i)::uuid`},
		{"bitcoin_sweep_runs", "id = @run", `'id', md5('n' || i)::uuid, 'reservation_id', md5('r' || i)::uuid`},
		{"bitcoin_sweep_intents", "txid = @txid", `'id', md5('v' || i)::uuid, 'run_id', md5('n' || i)::uuid,
			'reservation_id', md5('r' || i)::uuid, 'txid', ` + hash},
		{"bitcoin_sweep_transaction_links", "tx_hash = @txid AND is_treasury", `'id', md5('l' || i)::uuid,
			'run_id', md5('n' || i)::uuid, 'sweep_intent_id', md5('v' || i)::uuid,
			'chain_transaction_id', md5('t' || i)::uuid, 'tx_hash', ` + hash},
	} {
		columns := f.scalar(t, `SELECT string_agg(attname, ', ') FROM pg_attribute
			WHERE attrelid = ?::regclass AND attnum > 0 AND NOT attisdropped AND attgenerated = ''`, copied.table)
		testutil.WithTriggersDisabled(t, f.db, copied.table, func(tx *gorm.DB) {
			mustExec(t, tx, `
				INSERT INTO `+copied.table+` (`+columns+`)
				SELECT `+columns+` FROM (
				    SELECT (jsonb_populate_record(one, jsonb_build_object(`+copied.own+`))).*
				      FROM `+copied.table+` AS one, generate_series(1, @count) AS i WHERE one.`+copied.key+`) AS copy`,
				map[string]any{"count": settled, "run": runID, "txid": txid})
		})
	}
	if err := f.rewind(t, uuid.MustParse(f.scalar(t, `SELECT id::text FROM chain_transactions WHERE tx_hash = ?`,
		txid))); err != nil {
		t.Fatal(err)
	}
	tables := []string{"bitcoin_sweep_runs", "bitcoin_sweep_intents", "bitcoin_sweep_transaction_links", "chain_transactions"}
	for _, statistics := range []string{"from before the consolidations", "none"} {
		if statistics == "none" {
			mustExec(t, f.db, `SELECT count(pg_clear_relation_stats('public', relname::text)) FROM pg_class
				WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'i')`)
		}
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			store, err := NewStore(tx)
			if err != nil {
				return err
			}
			before := testutil.RowsRead(t, tx, tables...)
			runs, err := store.offChainSweeps(t.Context(), []uuid.UUID{f.blockchainID})
			if err != nil {
				return err
			}
			if read := testutil.RowsRead(t, tx, tables...) - before; len(runs) != 1 || runs[0].ID != runID || read > 40 {
				t.Errorf("statistics %s: %d consolidations from %d rows, want the reorged one beside %d settled", statistics,
					len(runs), read, settled)
			}
			before = testutil.RowsRead(t, tx, tables...)
			if err := store.LinkSweepTransaction(t.Context(), "sweep-worker", []uuid.UUID{f.blockchainID}); !errors.Is(err,
				ErrSweepNotSettled) {
				return fmt.Errorf("the link with nothing to link: %w", err)
			}
			if read := testutil.RowsRead(t, tx, tables...) - before; read > 40 {
				t.Errorf("statistics %s: the link read %d rows with nothing to link beside %d settled", statistics, read, settled)
			}
			return nil
		}); err != nil {
			t.Fatalf("statistics %s: %v", statistics, err)
		}
	}
}

// Nothing proves a reorged Bitcoin payout's bytes dead, a coin of it seen spent elsewhere included: the door gives none
// of its money back.
func TestTheReorgDoorRefusesABitcoinPayoutOffChain(t *testing.T) {
	t.Parallel()
	f, _, _ := reorgedBitcoinPayout(t, true)
	f.observeSpend(t, foreignSpend, []string{nonPalindromicTxID + ":0"})
	before := f.writtenRows(t)
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		_, err = ops.FailReorgedPayout(t.Context(), runtime, ops.FailReorgedPayoutRequest{
			WithdrawalID: f.withdrawalID, Operator: "owner@example.test", Reason: "checked on an explorer",
		})
	})
	if !errors.Is(err, ops.ErrReorgedPayoutMayLand) {
		t.Fatalf("the door on a Bitcoin payout off chain = %v, want ErrReorgedPayoutMayLand", err)
	}
	if after := f.writtenRows(t); after != before {
		t.Fatalf("the refused door wrote:\n%s\nwas\n%s", after, before)
	}
}
