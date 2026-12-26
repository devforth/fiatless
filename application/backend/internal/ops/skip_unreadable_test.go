package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const (
	skipReason  = "a stranger's transaction, looked up in an explorer"
	treasury    = "TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy"
	strangerKey = "TJRabPrwbZy45sbavfcjinPJC18kjpRTv8"
)

var unreadBlock, unreadTx = strings.Repeat("be", 32), strings.Repeat("7c", 32)

// A Tron network whose scanner stands on block 2, on one transaction it cannot read.
type unreadableFixture struct {
	db                  *gorm.DB
	network, checkpoint uuid.UUID
}

func newUnreadableFixture(t *testing.T) unreadableFixture {
	t.Helper()
	db := testutilDB(t)
	checkpoint, network := haltedCheckpoint(t, db)
	testutil.MustExec(t, db, `UPDATE chain_sync_checkpoints SET halted_at = NULL, halt_reason = NULL,
		last_error = 'tron_contract_unreadable' WHERE id = ?`, checkpoint)
	f := unreadableFixture{db: db, network: network, checkpoint: checkpoint}
	f.unread(t, unreadBlock, unreadTx, 2, strangerKey)
	return f
}

func (f unreadableFixture) unread(t *testing.T, block, transaction string, position int, signer string) {
	t.Helper()
	testutil.MustExec(t, f.db, `INSERT INTO unreadable_transactions
		(blockchain_id, block_hash, tx_hash, block_position, signers, sender) VALUES (?, ?, ?, ?, ARRAY[?], ?)`,
		f.network, block, transaction, position, signer, signer)
}

// What the node's answers prove and what the last one claims, "" for a sender it does not show for sure.
func (f unreadableFixture) shown(t *testing.T, sender string, signers ...string) {
	t.Helper()
	testutil.MustExec(t, f.db, `UPDATE unreadable_transactions SET sender = NULLIF(?, ''), signers = ?::text[]`,
		sender, "{"+strings.Join(signers, ",")+"}")
}

func (f unreadableFixture) asset(t *testing.T) uuid.UUID {
	t.Helper()
	var asset uuid.UUID
	if err := f.db.Raw(`SELECT id FROM chain_assets WHERE blockchain_id = ?`, f.network).Row().Scan(&asset); err != nil {
		t.Fatal(err)
	}
	return asset
}

// A customer address of a network.
func customerAddress(t *testing.T, db *gorm.DB, network uuid.UUID) string {
	t.Helper()
	var address string
	if err := db.Raw(`SELECT address FROM deposit_wallets WHERE id = ?`,
		testutil.SeedDepositWallet(t, db, network, "customer")).Scan(&address).Error; err != nil || address == "" {
		t.Fatalf("customer address %q: %v", address, err)
	}
	return address
}

func (f unreadableFixture) skip(t *testing.T, block, transaction string, event uuid.UUID) (SkipUnreadableResult, error) {
	t.Helper()
	return asRuntime(t, f.db, func(runtime *gorm.DB) (SkipUnreadableResult, error) {
		return SkipUnreadable(context.Background(), runtime, SkipUnreadableRequest{NetworkID: f.network,
			BlockHash: block, TxHash: transaction, NothingLeftOwnAddresses: true, Operator: "operator:console",
			Reason: skipReason, ConsoleAuditEventID: event})
	})
}

func (f unreadableFixture) event(t *testing.T, block, transaction string) uuid.UUID {
	t.Helper()
	return testutil.ConsoleAuditEvent(t, f.db, skipUnreadableConsoleAction, "blockchain", f.network.String(),
		skipDecision(block, transaction))
}

func skipDecision(block, transaction string) map[string]any {
	return map[string]any{"reason": skipReason, "block": block, "transaction": transaction,
		"nothing_left_own_addresses": true}
}

// The view as the console's role reads it.
func (f unreadableFixture) waiting(t *testing.T) string {
	t.Helper()
	var rows []string
	testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		if err := console.Raw(`SELECT concat_ws(' ', block_position, left(tx_hash, 2), COALESCE(ours::text, 'unknown'))
			FROM unreadable_transactions_waiting WHERE blockchain_id = ? ORDER BY block_position, tx_hash`, f.network).
			Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
	})
	return strings.Join(rows, ", ")
}

func TestTheSkipDoorSkipsATransactionOnceAndRecordsThePerson(t *testing.T) {
	f := newUnreadableFixture(t)
	skipped, err := f.skip(t, unreadBlock, unreadTx, f.event(t, unreadBlock, unreadTx))
	if err != nil || skipped.NetworkID != f.network || skipped.BlockHash != unreadBlock || skipped.TxHash != unreadTx {
		t.Fatalf("skip = %+v, %v", skipped, err)
	}
	var recorded string
	if err := f.db.Raw(`
		SELECT concat_ws(' ', audit.action, audit.target_type, audit.target_id, audit.after_state ->> 'block',
		                 audit.after_state ->> 'transaction', audit.after_state ->> 'position',
		                 audit.after_state ->> 'nothing_left_own_addresses', audit.metadata ->> 'reason')
		  FROM unreadable_transactions AS unread JOIN audit_events AS audit ON audit.id = unread.skip_audit_event_id
		 WHERE unread.blockchain_id = ? AND audit.id = ?`, f.network, skipped.AuditEventID).Scan(&recorded).Error; err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("chain_sync_checkpoint.skip_unreadable chain_sync_checkpoint %s %s %s 2 true %s", f.checkpoint,
		unreadBlock, unreadTx, skipReason); recorded != want {
		t.Fatalf("the skip's audit row = %q, want %q", recorded, want)
	}
	if left := f.waiting(t); left != "" {
		t.Fatalf("a skipped transaction still waits: %s", left)
	}
	_, err = f.skip(t, unreadBlock, unreadTx, f.event(t, unreadBlock, unreadTx))
	requireDoorRefusal(t, err, TransactionAlreadySkipped)
}

// A refusal leaves no decision and no audit row of its own.
func (f unreadableFixture) requireRefused(t *testing.T, code string) {
	t.Helper()
	_, err := f.skip(t, unreadBlock, unreadTx, f.event(t, unreadBlock, unreadTx))
	requireDoorRefusal(t, err, code)
	var left int64
	if err := f.db.Raw(`SELECT (SELECT count(*) FROM audit_events WHERE action = ?) +
		(SELECT count(*) FROM unreadable_transactions WHERE skip_audit_event_id IS NOT NULL)`,
		skipUnreadableAuditAction).Scan(&left).Error; err != nil || left != 0 {
		t.Fatalf("the refused skip left %d rows (%v)", left, err)
	}
}

func TestTheSkipDoorRefusesWhatNothingWaitsFor(t *testing.T) {
	f := newUnreadableFixture(t)
	if _, err := f.skip(t, strings.Repeat("aa", 32), unreadTx, f.event(t, strings.Repeat("aa", 32), unreadTx)); !errors.Is(err, ErrConsoleDoorNotFound) {
		t.Fatalf("a transaction of another block = %v, want not found", err)
	}
	// Read since, by another node.
	testutil.MustExec(t, f.db, `UPDATE chain_sync_checkpoints SET last_error = NULL WHERE id = ?`, f.checkpoint)
	f.requireRefused(t, TransactionNotWaiting)
}

// What nothing proves is the person's word: without it no skip, and with it the skip goes through and records it.
func TestASkipNeedsThePersonsWordThatNothingLeftOurAddresses(t *testing.T) {
	f := newUnreadableFixture(t)
	event := f.event(t, unreadBlock, unreadTx)
	request := SkipUnreadableRequest{NetworkID: f.network, BlockHash: unreadBlock, TxHash: unreadTx,
		Operator: "operator:console", Reason: skipReason, ConsoleAuditEventID: event}
	if _, err := SkipUnreadable(t.Context(), f.db, request); !errors.Is(err, ErrInvalidConsoleDoor) ||
		!strings.Contains(err.Error(), "must attest") {
		t.Fatalf("a skip without the person's word = %v, want it invalid", err)
	}
	if got := f.waiting(t); got != "2 7c false" {
		t.Fatalf("after it the page lists %q, want the transaction still waiting", got)
	}
	if _, err := f.skip(t, unreadBlock, unreadTx, event); err != nil {
		t.Fatalf("the same skip with the person's word: %v", err)
	}
}

// Nothing proves it ours and nothing shows that it is not: the page cannot tell, and the person decides.
func TestATransactionNothingProvesOursIsThePersonsToSkip(t *testing.T) {
	for name, sender := range map[string]string{"no answer shows who sent it": "",
		"it names the treasury and a stranger signed it": treasury} {
		t.Run(name, func(t *testing.T) {
			f := newUnreadableFixture(t)
			testutil.BindTreasury(t, f.db, f.network, treasury)
			f.shown(t, sender, strangerKey)
			if got := f.waiting(t); got != "2 7c unknown" {
				t.Fatalf("the network's page is told %q, want that nobody can tell", got)
			}
			if _, err := f.skip(t, unreadBlock, unreadTx, f.event(t, unreadBlock, unreadTx)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Whoever signed it, by each thing that names an own address, and by the id of a send alone.
func TestATransactionOneOfOurAddressesSignedCannotBeSkipped(t *testing.T) {
	for name, arrange := range map[string]func(t *testing.T, f unreadableFixture){
		"a customer address signed it": func(t *testing.T, f unreadableFixture) {
			f.shown(t, strangerKey, strangerKey, customerAddress(t, f.db, f.network))
		},
		"the treasury signed it": func(t *testing.T, f unreadableFixture) {
			testutil.BindTreasury(t, f.db, f.network, treasury)
			f.shown(t, "", treasury)
		},
		"it is a send the gateway signed": func(t *testing.T, f unreadableFixture) {
			payout := seedQueuedPayout(t, f.db, f.network, f.asset(t), PayoutOverdueAfter)
			testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `
					INSERT INTO signed_transaction_intents (id, withdrawal_id, blockchain_id, chain_asset_id,
						signing_generation, withdrawal_fencing_token, protocol, protocol_identity, tx_hash,
						signed_transaction_bytes, signed_transaction_sha256, signer_key_reference, signed_by, signed_at,
						tron_expiration)
					SELECT ?, id, blockchain_id, chain_asset_id, 1, 1, 'tron', '{}'::jsonb, ?, 'bytes'::bytea,
					       sha256('bytes'::bytea), 'test-key', 'skip-test', now(), now() FROM withdrawals WHERE id = ?`,
					uuid.New(), unreadTx, payout)
			})
			// The id alone tells: no answer need show who signed it.
			f.shown(t, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnreadableFixture(t)
			arrange(t, f)
			if got := f.waiting(t); got != "2 7c true" {
				t.Fatalf("the network's page is told %q, want the transaction as one of ours", got)
			}
			f.requireRefused(t, TransactionIsOurs)
		})
	}
}

// Our addresses of another network, and an own address that signed nothing, leave it a stranger's.
func TestATransactionAStrangerSignedCanBeSkipped(t *testing.T) {
	f := newUnreadableFixture(t)
	testutil.BindTreasury(t, f.db, f.network, treasury)
	customerAddress(t, f.db, f.network)
	elsewhere, _ := seedTronNetwork(t, f.db)
	theirs := customerAddress(t, f.db, elsewhere)
	f.shown(t, theirs, strangerKey, theirs)
	if got := f.waiting(t); got != "2 7c false" {
		t.Fatalf("the network's page is told %q, want a stranger's transaction", got)
	}
	if _, err := f.skip(t, unreadBlock, unreadTx, f.event(t, unreadBlock, unreadTx)); err != nil {
		t.Fatal(err)
	}
}

func TestTheViewListsOnlyWhatAScannerOrAWalkStandsOn(t *testing.T) {
	f := newUnreadableFixture(t)
	// One the scanner passed, and one it read ahead to and will stand on next.
	f.unread(t, unreadBlock, strings.Repeat("1a", 32), 1, strangerKey)
	f.unread(t, unreadBlock, strings.Repeat("3a", 32), 3, strangerKey)
	scanner := func(set string) {
		t.Helper()
		testutil.MustExec(t, f.db, `UPDATE chain_sync_checkpoints SET `+set+` WHERE id = ?`, f.checkpoint)
	}
	wants := func(when, want string) {
		t.Helper()
		if got := f.waiting(t); got != want {
			t.Errorf("%s: the page lists %q, want %q", when, got, want)
		}
	}
	wants("the scanner stands on block 2", "2 7c false, 3 3a false")
	// A reorg replaced block 2 and the scanner asks for what the new one holds; then the first block comes back.
	forked := strings.Repeat("cf", 32)
	f.unread(t, forked, strings.Repeat("2b", 32), 2, strangerKey)
	wants("another block stands at 2", "2 2b false, 3 3a false")
	testutil.MustExec(t, f.db, `UPDATE unreadable_transactions SET asked_at = clock_timestamp() WHERE tx_hash = ?`, unreadTx)
	wants("the first block is back", "2 7c false, 3 3a false")
	scanner(`halted_at = now(), halt_reason = 'reorg deeper than policy'`)
	wants("the scanner is halted", "")
	scanner(`halted_at = NULL, halt_reason = NULL, last_error = NULL`)
	wants("the scanner reads on", "")

	job := uuid.New()
	customerAddress(t, f.db, f.network)
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO history_backfill_jobs (id, wallet_id, blockchain_id, provider, stream, generation,
				frozen_upper_boundary, opaque_cursor, allowlist_revision, status, max_attempts, last_error, last_error_at,
				next_attempt_at, created_at)
			SELECT ?, id, ?, 'tronscan', 'tron_transactions', 1, '{"position": 1}', '{}', 1, 'pending', 4,
			       'history_tron_contract_unreadable: Tron block 1', now(), now(), now() FROM wallets`, job, f.network).
			Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO history_backfill_job_assets (history_backfill_job_id, blockchain_id, chain_asset_id)
			VALUES (?, ?, ?)`, job, f.network, f.asset(t)).Error
	}); err != nil {
		t.Fatal(err)
	}
	wants("a walk stands on block 1", "1 1a false")
	walk := func(set string) {
		t.Helper()
		testutil.MustExec(t, f.db, `UPDATE history_backfill_jobs SET `+set+` WHERE id = ?`, job)
	}
	// The walk went on to another block: it asks for what it waits on at least every five minutes.
	asked := func(ago string) {
		t.Helper()
		testutil.MustExec(t, f.db, `UPDATE unreadable_transactions SET asked_at = now() - ?::interval
			WHERE block_position = 1`, ago)
	}
	asked("11 minutes")
	wants("the walk asked for it eleven minutes ago", "")
	asked("9 minutes")
	wants("the walk asked for it nine minutes ago", "1 1a false")
	walk(`last_error = 'history_tron_node_info_unlisted: Tron block 1'`)
	wants("the walk waits for the node", "")
	walk(`last_error = 'history_tron_contract_unreadable: Tron block 1', status = 'failed', next_attempt_at = NULL, completed_at = now()`)
	wants("the walk ended", "")
}
