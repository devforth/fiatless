package schemarules

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const consoleChannel = "console_changes"

// The console listens on its own connection as fiatless_admin; so does this.
type consoleListener struct {
	conn   *pgx.Conn
	fences int
}

func listenAsTheConsole(t *testing.T, db *gorm.DB) *consoleListener {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testutil.PostgresRoleDSN(t, db, testutil.PostgresAdminRole))
	if err != nil {
		t.Fatalf("connect the listener: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx, "LISTEN "+consoleChannel); err != nil {
		t.Fatalf("LISTEN %s: %v", consoleChannel, err)
	}
	return &consoleListener{conn: conn}
}

// Tables heard since the last call. The listener's own notification arrives after every earlier
// commit's, so reading up to it neither sleeps nor misses one.
func (l *consoleListener) heard(t *testing.T) []string {
	t.Helper()
	l.fences++
	fence := fmt.Sprintf("fence-%d", l.fences)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := l.conn.Exec(ctx, "SELECT pg_notify($1, $2)", consoleChannel, fence); err != nil {
		t.Fatalf("send %s: %v", fence, err)
	}
	var tables []string
	for {
		notification, err := l.conn.WaitForNotification(ctx)
		if err != nil {
			t.Fatalf("wait for %s after %v: %v", fence, tables, err)
		}
		if notification.Payload == fence {
			return tables
		}
		// An earlier call's fence, left behind when that call failed.
		if strings.HasPrefix(notification.Payload, "fence-") {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(notification.Payload), &payload); err != nil {
			t.Fatalf("payload %q is not JSON: %v", notification.Payload, err)
		}
		table, named := payload["t"].(string)
		if len(payload) != 1 || !named {
			t.Fatalf("payload %q carries more than the table's name", notification.Payload)
		}
		tables = append(tables, table)
	}
}

func (l *consoleListener) expect(t *testing.T, when string, want ...string) {
	t.Helper()
	if got := l.heard(t); !slices.Equal(got, want) {
		t.Errorf("%s: the console heard %q, want %q", when, got, want)
	}
}

// One transaction as role, rolled back or committed once body returns.
func inTransaction(t *testing.T, db *gorm.DB, role string, commit bool, body func(tx *gorm.DB)) {
	t.Helper()
	testutil.WithPostgresRole(t, db, role, func(roleDB *gorm.DB) {
		tx := roleDB.Begin()
		if tx.Error != nil {
			t.Fatalf("begin as %s: %v", role, tx.Error)
		}
		// A Fatal inside body must still end the transaction: the connection cannot close under one.
		ended := false
		defer func() {
			if !ended {
				tx.Rollback()
			}
		}()
		body(tx)
		end := tx.Rollback
		if commit {
			end = tx.Commit
		}
		ended = true
		if err := end().Error; err != nil {
			t.Fatalf("end the transaction as %s: %v", role, err)
		}
	})
}

// Exactly rows rows: an update that matched nothing is silent for the wrong reason.
func write(t *testing.T, tx *gorm.DB, rows int64, query string, args ...any) {
	t.Helper()
	statement := strings.Join(strings.Fields(query)[:3], " ")
	result := tx.Exec(query, args...)
	if result.Error != nil {
		t.Fatalf("%s: %v", statement, result.Error)
	}
	if result.RowsAffected != rows {
		t.Fatalf("%s touched %d rows, want %d", statement, result.RowsAffected, rows)
	}
}

// What wakes the console, by the table written and, where it differs, the topic heard. An update that lists columns wakes
// it only when one of them changes: a lease, a cursor or a rewrite of the same values stays silent.
var consoleWakes = map[string]string{
	"audit_events":                        "INSERT",
	"bitcoin_sweep_runs":                  "INSERT; UPDATE OF status, failure_code",
	"chain_assets":                        "INSERT OR UPDATE",
	"chain_signer_bindings > wallet_meta": "UPDATE OF main_address",
	"chain_sweep_policies":                "INSERT OR DELETE OR UPDATE",
	"chain_sweep_switches":                "INSERT OR UPDATE",
	"chain_sync_checkpoints": "INSERT; UPDATE OF next_position, observed_position, safe_position, finalized_position, " +
		"node_heads_observed_at, last_successful_scan_at, scanner_stale, scanner_lag, halted_at, " +
		"halt_reason, last_error",
	"chain_transactions": "INSERT; UPDATE OF state, current_confirmation_count, remaining_confirmation_count, " +
		"progress_percent, scanner_stale, sender_address, recipient_address, fee, confirmed_at",
	"deposit_gap_incidents": "INSERT; UPDATE OF status, chain_balance, ledger_balance, delta, closed_at, credited_by, " +
		"credit_reason, credit_tx_hash",
	"deposit_wallets": "INSERT; UPDATE OF status, address, actual_address_type, history_sync_status, " +
		"history_sync_failure_code, history_sync_failure_message, history_sync_completed_at",
	"ledger_postings":          "INSERT",
	"market_rate_observations": "INSERT OR UPDATE",
	"market_rate_provider_polls": "INSERT; UPDATE OF next_poll_at, last_attempt_at, last_success_at, last_error_code, " +
		"consecutive_failures",
	"market_rate_source_states": "INSERT OR UPDATE",
	"node_read_modes":           "INSERT OR DELETE OR UPDATE",
	"outbound_reconciliation_cases": "INSERT; UPDATE OF status, attention_reason_code, attention_requested_at, attempt_count, " +
		"last_safe_error_code, last_error_at, safe_context, resolution_code, resolution_actor_id, " +
		"resolved_at",
	"payment_holds":   "INSERT; UPDATE OF status, amount, destination_address, destination_tag, reason",
	"treasury_counts": "INSERT",
	"treasury_custody": "INSERT; UPDATE OF position, block_hash, source, treasury_balance, unsettled_reason, " +
		"treasury_counted",
	"treasury_funding_gates":    "INSERT",
	"treasury_funding_refusals": "INSERT",
	"treasury_incidents":        "INSERT OR UPDATE",
	"treasury_payout_headroom":  "INSERT; UPDATE OF fundable, covered",
	"wallet_meta": "INSERT; UPDATE OF history_sync_status, history_sync_failure_code, " +
		"history_sync_failure_message, history_sync_completed_at",
	"withdrawal_reservations": "INSERT OR UPDATE",
	"withdrawals > internal_moves": "INSERT WHEN new.kind <> 'payout'; UPDATE OF status, chain_transaction_id, tx_hash, last_error, " +
		"failure_code, completed_at WHEN new.kind <> 'payout'",
	"withdrawals": "INSERT WHEN new.kind = 'payout'; UPDATE OF status, chain_transaction_id, tx_hash, " +
		"attempt_count, max_attempts, next_attempt_at, last_attempt_at, last_error, failure_code, " +
		"failure_message, broadcast_at, completed_at WHEN new.kind = 'payout'",
	"xrpl_account_reserves": "INSERT; UPDATE OF xrp_balance_drops, owner_count, reserve_base_drops, reserve_increment_drops",
}

// Each enabled trigger's events, and the rest of its condition once "one of its columns changed" is taken out.
func readConsoleWakes(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	var definitions []string
	if err := db.Raw(`
		SELECT pg_get_triggerdef(oid) FROM pg_trigger
		 WHERE tgfoid = 'public.notify_console_change()'::regprocedure AND tgenabled = 'O' AND NOT tgisinternal
		 ORDER BY tgrelid::regclass::text, tgname`).Scan(&definitions).Error; err != nil {
		t.Fatalf("read the console triggers: %v", err)
	}
	wakes := map[string]string{}
	for _, definition := range definitions {
		part := consoleTrigger.FindStringSubmatch(definition)
		if part == nil {
			t.Fatalf("a console trigger that is not an AFTER row trigger: %s", definition)
		}
		events, table, condition, topic := part[1], part[2], part[3], cmp.Or(part[4], part[2])
		var changed []string
		if _, columns, listed := strings.Cut(events, "UPDATE OF "); listed {
			for column := range strings.SplitSeq(columns, ", ") {
				changed = append(changed, "old."+column+" IS DISTINCT FROM new."+column)
			}
		}
		// The bracket shows that the kind is asked of every column, not of the first one only.
		condition = strings.NewReplacer("AND ((", "AND [", "(", "", ")", "", "::text", "").Replace(condition)
		condition, compared := strings.CutSuffix(condition, strings.Join(changed, " OR "))
		if !compared {
			events += ", CHANGED OR NOT"
		}
		if condition = strings.TrimSuffix(condition, " AND ["); condition != "" {
			events += " WHEN " + condition
		}
		if topic != table {
			table += " > " + topic
		}
		wakes[table] = strings.TrimPrefix(wakes[table]+"; "+strings.ReplaceAll(events, `"`, ""), "; ")
	}
	return wakes
}

var consoleTrigger = regexp.MustCompile(
	`^CREATE TRIGGER \w+ AFTER (.+) ON public\.(\w+) FOR EACH ROW (?:WHEN \((.+)\) )?EXECUTE FUNCTION (?:public\.)?notify_console_change\((?:'(\w+)')?\)$`)

// The topics the console hears.
func notifyingTables(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var topics []string
	for key := range readConsoleWakes(t, db) {
		topics = append(topics, key[strings.LastIndex(key, " ")+1:])
	}
	slices.Sort(topics)
	return slices.Compact(topics)
}

// 64 bare hex digits, as Tron spells a hash.
func tronHash() string {
	return strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
}

const (
	liveTreasury = "TConsoLiveTestTreasuryAddress12345"
	liveDeposit  = "TConsoLiveTestDepositAddress123456"
)

type liveFixture struct {
	*paymentFixture
	accountID, otherChainID uuid.UUID
}

// A Tron network with a customer, a funded ledger account and a healthy live checkpoint, all as the owner.
func seedLiveFixture(t *testing.T) *liveFixture {
	t.Helper()
	f := &liveFixture{
		paymentFixture: seedPaymentFixture(t, "tron", "2b6653dc", liveTreasury, liveDeposit),
		accountID:      uuid.New(), otherChainID: uuid.New(),
	}
	mustExec(t, f.db, `
		INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id) VALUES (?, ?, ?)`,
		f.accountID, f.blockchainID, f.assetID)
	f.adjust(t, f.db, "5", f.adjustmentAudit(t))

	// A reservation needs exactly one healthy canonical live checkpoint on its network.
	blockID, blockHash := uuid.New(), tronHash()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, status, parent_hash, block_time)
		VALUES (?, ?, 100, ?, 'canonical', 'fixture-parent', now())`, blockID, f.blockchainID, blockHash)
	mustExec(t, f.db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision,
			version, observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at,
			scanner_stale, scanner_lag
		) VALUES (?, ?, 'live:tron:canonical:v1', 101, ?, ?, 1, 1, 100, ?, clock_timestamp(), clock_timestamp(), false, 0)`,
		uuid.New(), f.blockchainID, blockID, blockHash, blockHash)

	// A second network with no custody root yet, for the inserts that are one per network.
	otherCoinID, otherChain := uuid.New(), uuid.New()
	suffix := f.otherChainID.String()[:8]
	mustExec(t, f.db, `
		INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Live Other Coin', 'LOC')`,
		otherCoinID, "loc-"+suffix)
	mustExec(t, f.db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Live Other Chain', 'LOC', ?, true)`, otherChain, "loc-"+suffix, otherCoinID)
	mustExec(t, f.db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Live other network', 'LOC', 'testnet')`, f.otherChainID, otherChain)
	return f
}

// An adjustment's provenance; the ledger takes one adjustment per audit event.
func (f *liveFixture) adjustmentAudit(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (?, 'system', 'console-live-test', 'ledger.adjustment', 'ledger_account', ?, clock_timestamp())`,
		id, f.accountID.String())
	return id
}

func (f *liveFixture) adjust(t *testing.T, tx *gorm.DB, amount string, auditID uuid.UUID) {
	t.Helper()
	write(t, tx, 1, `
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
			role, source_type, audit_event_id, created_by, effective_at
		) VALUES (?, ?, ?, ?, 'credit', ?::numeric, 'adjustment', 'operator_adjustment', ?,
		          'console-live-test', clock_timestamp())`,
		uuid.New(), f.accountID, f.blockchainID, f.assetID, amount, auditID)
}

func (f *liveFixture) queueWithdrawal(t *testing.T, tx *gorm.DB) uuid.UUID {
	t.Helper()
	id := uuid.New()
	write(t, tx, 1, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount,
			destination_type, destination_address, fee_policy, status, next_attempt_at, requested_by, external_id
		) VALUES (?, ?, ?, 1, 'address', 'TConsoLiveTestPayoutDestination123',
		          'normal', 'queued', clock_timestamp(), 'console-live-test', gen_random_uuid()::text)`,
		id, f.blockchainID, f.assetID)
	return id
}

// A sweep of the customer's native to the bound treasury, as the planner queues it.
func (f *liveFixture) queueSweep(t *testing.T, tx *gorm.DB) uuid.UUID {
	t.Helper()
	id := uuid.New()
	write(t, tx, 1, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
			max_fee_atomic, amount, destination_type, destination_address, fee_policy, status,
			next_attempt_at, requested_by
		) VALUES (?, ?, ?, 'sweep', ?, ?, 1000, 1, 'address', ?, 'normal', 'queued', clock_timestamp(),
		          'console-live-test')`,
		id, f.blockchainID, f.assetID, f.depositID, f.depositAddress, f.walletAddress)
	return id
}

// The lane's fenced claim: fence and attempt go up by exactly one.
func claimWithdrawal(t *testing.T, tx *gorm.DB, id uuid.UUID, owner string) {
	t.Helper()
	write(t, tx, 1, `
		UPDATE withdrawals
		   SET status = 'signing', next_attempt_at = NULL,
		       lease_owner = ?, lease_acquired_at = clock_timestamp(),
		       lease_expires_at = clock_timestamp() + interval '5 minutes',
		       lease_fencing_token = lease_fencing_token + 1,
		       attempt_count = attempt_count + 1, last_attempt_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'queued'`, owner, id)
}

func (f *liveFixture) signingWithdrawal(t *testing.T, owner string) uuid.UUID {
	t.Helper()
	id := f.queueWithdrawal(t, f.db)
	claimWithdrawal(t, f.db, id, owner)
	return id
}

func (f *liveFixture) signIntent(t *testing.T, withdrawalID uuid.UUID, owner, txHash string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	// Text, not []byte: gorm would spread a byte slice into a value list.
	signed := "console-live-test:" + id.String()
	write(t, f.db, 1, `
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token,
			protocol, protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256,
			signer_key_reference, signed_by, signed_at, tron_expiration
		) VALUES (?, ?, ?, ?, 1, 1, 'tron', '{}'::jsonb, ?, convert_to(?, 'UTF8'),
		          sha256(convert_to(?, 'UTF8')), 'console-live-test-key', ?,
		          clock_timestamp(), clock_timestamp())`,
		id, withdrawalID, f.blockchainID, f.assetID, txHash, signed, signed, owner)
	return id
}

// Not yet in a block: count mode, no confirmations.
func (f *liveFixture) recordTransaction(t *testing.T, tx *gorm.DB, state, txHash string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	revertedAt := "NULL"
	if state == "reverted" {
		revertedAt = "clock_timestamp()"
	}
	write(t, tx, 1, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, state, effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, reverted_at, confirmation_calculated_at,
			scanner_stale
		) VALUES (?, ?, ?, ?, ?, ?, 2, 0, 2, 0, `+revertedAt+`, clock_timestamp(), false)`,
		id, f.blockchainID, txHash, state, f.policyID, f.policyVersion)
	return id
}

func workerAudit(t *testing.T, tx *gorm.DB) {
	t.Helper()
	write(t, tx, 1, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (?, 'worker', 'console-live-test', 'sweep.completed', 'blockchain', ?, clock_timestamp())`,
		uuid.New(), uuid.NewString())
}

// A write a page shows, or one it must not, made by the role that makes it in production.
type liveWrite struct {
	what  string
	role  string
	apply func(t *testing.T, tx *gorm.DB)
}

// setup runs as the owner and is not heard; changes[0] also runs rolled back; bookkeeping must stay silent.
type liveTable struct {
	table       string
	setup       func(t *testing.T)
	changes     []liveWrite
	bookkeeping *liveWrite
}

func liveTables(f *liveFixture) []liveTable {
	runtime, admin := testutil.PostgresRuntimeRole, testutil.PostgresAdminRole
	var transactionID, withdrawalID, sweepID, checkpointID uuid.UUID

	return []liveTable{
		{
			table: "chain_transactions",
			changes: []liveWrite{
				{"the scanner records a transaction", runtime, func(t *testing.T, tx *gorm.DB) {
					transactionID = f.recordTransaction(t, tx, "detected", tronHash())
				}},
				{"the watchdog marks it stale", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `UPDATE chain_transactions SET scanner_stale = TRUE
						WHERE id = ? AND scanner_stale IS DISTINCT FROM TRUE`, transactionID)
				}},
			},
			// The confirmation worker rewrites the whole snapshot every block; here nothing shown moved.
			bookkeeping: &liveWrite{"a recalculation that changes nothing shown", runtime, func(t *testing.T, tx *gorm.DB) {
				write(t, tx, 1, `
					UPDATE chain_transactions
					   SET state = state, current_confirmation_count = current_confirmation_count,
					       remaining_confirmation_count = remaining_confirmation_count,
					       progress_percent = progress_percent,
					       scanner_stale = scanner_stale, processed_position = 57, scanner_lag = 3,
					       confirmation_calculated_at = clock_timestamp(), updated_at = clock_timestamp()
					 WHERE id = ?`, transactionID)
			}},
		},
		{
			table: "chain_sync_checkpoints",
			changes: []liveWrite{
				{"a new stream", runtime, func(t *testing.T, tx *gorm.DB) {
					checkpointID = uuid.New()
					write(t, tx, 1, `
						INSERT INTO chain_sync_checkpoints (id, blockchain_id, stream, next_position, allowlist_revision)
						VALUES (?, ?, ?, 0, 1)`, checkpointID, f.blockchainID, "console-live-test:"+checkpointID.String()[:8])
				}},
				{"the scanner advances", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `UPDATE chain_sync_checkpoints
						SET next_position = next_position + 1, version = version + 1, updated_at = CURRENT_TIMESTAMP
						WHERE id = ?`, checkpointID)
				}},
			},
			bookkeeping: &liveWrite{"the scanner's lease claim", runtime, func(t *testing.T, tx *gorm.DB) {
				write(t, tx, 1, `
					UPDATE chain_sync_checkpoints
					   SET lease_owner = 'scanner-live-test', lease_acquired_at = CURRENT_TIMESTAMP,
					       lease_expires_at = CURRENT_TIMESTAMP + interval '30 seconds', updated_at = CURRENT_TIMESTAMP
					 WHERE id = ? AND lease_owner IS NULL`, checkpointID)
			}},
		},
		{
			table: "withdrawals",
			changes: []liveWrite{
				{"a payout is queued", runtime, func(t *testing.T, tx *gorm.DB) {
					withdrawalID = f.queueWithdrawal(t, tx)
				}},
				{"the lane claims it", runtime, func(t *testing.T, tx *gorm.DB) {
					claimWithdrawal(t, tx, withdrawalID, "signer-live-test")
				}},
			},
			bookkeeping: &liveWrite{"a lease renewal", runtime, func(t *testing.T, tx *gorm.DB) {
				write(t, tx, 1, `
					UPDATE withdrawals
					   SET lease_expires_at = GREATEST(lease_expires_at, clock_timestamp() + interval '10 minutes'),
					       updated_at = clock_timestamp()
					 WHERE id = ? AND status = 'signing' AND lease_owner = 'signer-live-test'`, withdrawalID)
			}},
		},
		{
			// A sweep or a gas top-up is heard as an internal move, never as a payout.
			table: "internal_moves",
			setup: func(t *testing.T) {
				mustExec(t, f.db, `
					INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, changed_by,
					       change_reason)
					VALUES (?, ?, 1, 'console-live-test', 'a sweep needs its asset swept')`, f.assetID, f.blockchainID)
			},
			changes: []liveWrite{
				{"a sweep is queued", runtime, func(t *testing.T, tx *gorm.DB) { sweepID = f.queueSweep(t, tx) }},
				{"its waiting is recorded", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						UPDATE withdrawals SET last_error = 'node_not_ready', last_error_at = clock_timestamp(),
						       next_attempt_at = clock_timestamp() + interval '1 minute', updated_at = clock_timestamp()
						 WHERE id = ? AND status = 'queued'`, sweepID)
				}},
				{"the lane claims it", runtime, func(t *testing.T, tx *gorm.DB) {
					claimWithdrawal(t, tx, sweepID, "sweeper-live-test")
				}},
			},
			bookkeeping: &liveWrite{"a lease renewal", runtime, func(t *testing.T, tx *gorm.DB) {
				write(t, tx, 1, `
					UPDATE withdrawals
					   SET lease_expires_at = GREATEST(lease_expires_at, clock_timestamp() + interval '10 minutes'),
					       updated_at = clock_timestamp()
					 WHERE id = ? AND status = 'signing' AND lease_owner = 'sweeper-live-test'`, sweepID)
			}},
		},
		{
			table: "audit_events",
			changes: []liveWrite{
				{"a worker records an event", runtime, workerAudit},
				{"the console records an operator's action", admin, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
						VALUES (?, 'admin_user', 'operator-live-test', 'admin_console.live_test', 'blockchain', ?,
						        clock_timestamp())`, uuid.New(), f.blockchainID.String())
				}},
			},
		},
	}
}

// Rolled back: silent. Committed: exactly one {"t": table}, and not before COMMIT. Bookkeeping: silent. One function
// sends for every table, so a few tables show it; each table is held to what wakes it.
func TestAConsoleTableNotifiesOnceAfterCommitAndNeverForBookkeeping(t *testing.T) {
	f := seedLiveFixture(t)
	listener := listenAsTheConsole(t, f.db)

	wakes := readConsoleWakes(t, f.db)
	for table, want := range consoleWakes {
		if wakes[table] != want {
			t.Errorf("%s wakes the console on %q, want %q", table, wakes[table], want)
		}
		delete(wakes, table)
	}
	if len(wakes) > 0 {
		t.Errorf("consoleWakes does not state %q", wakes)
	}

	for _, c := range liveTables(f) {
		t.Run(c.table, func(t *testing.T) {
			if c.setup != nil {
				c.setup(t)
			}
			listener.heard(t)

			first := c.changes[0]
			inTransaction(t, f.db, first.role, false, func(tx *gorm.DB) { first.apply(t, tx) })
			listener.expect(t, first.what+", rolled back")

			for _, change := range c.changes {
				inTransaction(t, f.db, change.role, true, func(tx *gorm.DB) {
					change.apply(t, tx)
					listener.expect(t, change.what+", before COMMIT")
				})
				listener.expect(t, change.what+", after COMMIT", c.table)
			}

			if c.bookkeeping != nil {
				inTransaction(t, f.db, c.bookkeeping.role, true, func(tx *gorm.DB) { c.bookkeeping.apply(t, tx) })
				listener.expect(t, c.bookkeeping.what)
			}
		})
	}

	t.Run("several rows in one transaction", func(t *testing.T) {
		listener.heard(t)
		inTransaction(t, f.db, testutil.PostgresRuntimeRole, true, func(tx *gorm.DB) {
			workerAudit(t, tx)
			workerAudit(t, tx)
			first := f.recordTransaction(t, tx, "detected", tronHash())
			second := f.recordTransaction(t, tx, "detected", tronHash())
			write(t, tx, 2, `UPDATE chain_transactions SET scanner_stale = TRUE WHERE id IN (?, ?)`, first, second)
			f.queueWithdrawal(t, tx)
			f.queueWithdrawal(t, tx)
		})
		got := listener.heard(t)
		slices.Sort(got)
		if want := []string{"audit_events", "chain_transactions", "withdrawals"}; !slices.Equal(got, want) {
			t.Errorf("one transaction over three tables: the console heard %q, want each table once: %q", got, want)
		}
	})
}

// Read from the file the console ships, so the two lists cannot drift.
const liveTopicsSource = "../../../frontend/admin-app/custom/shared/liveTopics.ts"

var (
	tableTopicsBlock = regexp.MustCompile(`(?s)export const TABLE_TOPICS\b[^=]*=\s*\{(.*?)\n\};`)
	tableTopicsKey   = regexp.MustCompile(`(?m)^\s*([a-z][a-z0-9_]*)\s*:`)
)

func TestTheNotifyingTablesAreExactlyTheConsoleTopicTables(t *testing.T) {
	source, err := os.ReadFile(liveTopicsSource)
	if err != nil {
		t.Fatalf("read %s: %v", liveTopicsSource, err)
	}
	block := tableTopicsBlock.FindSubmatch(source)
	if block == nil {
		t.Fatalf("%s has no `export const TABLE_TOPICS = { ... };` block", liveTopicsSource)
	}
	var topicTables []string
	for _, key := range tableTopicsKey.FindAllSubmatch(block[1], -1) {
		topicTables = append(topicTables, string(key[1]))
	}
	slices.Sort(topicTables)
	if len(topicTables) == 0 || len(slices.Compact(slices.Clone(topicTables))) != len(topicTables) {
		t.Fatalf("TABLE_TOPICS parsed to %q: empty or repeated, so the comparison would prove nothing", topicTables)
	}

	if notifying := notifyingTables(t, testutil.NewPostgresDB(t)); !slices.Equal(notifying, topicTables) {
		t.Errorf("tables with a console trigger = %q\nTABLE_TOPICS in liveTopics.ts = %q\n"+
			"A table only in TABLE_TOPICS never moves its topics; one only in the database wakes no page.",
			notifying, topicTables)
	}
}
