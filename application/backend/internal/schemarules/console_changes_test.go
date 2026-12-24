package schemarules

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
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

// The names the console hears: a notifying trigger's table, or the one argument it names instead.
func notifyingTables(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var tables []string
	if err := db.Raw(`
		SELECT DISTINCT CASE WHEN tg.tgnargs = 0 THEN c.relname::text
		                     ELSE convert_from(substring(tg.tgargs FOR position('\x00'::bytea IN tg.tgargs) - 1), 'UTF8')
		                END
		  FROM pg_trigger AS tg
		  JOIN pg_class AS c ON c.oid = tg.tgrelid
		  JOIN pg_namespace AS n ON n.oid = c.relnamespace AND n.nspname = 'public'
		 WHERE NOT tg.tgisinternal
		   AND tg.tgfoid = 'public.notify_console_change()'::regprocedure
		 ORDER BY 1`).Scan(&tables).Error; err != nil {
		t.Fatalf("read the notifying tables: %v", err)
	}
	return tables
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
	coinID, accountID, otherChainID uuid.UUID
}

// A Tron network with a customer, a funded ledger account and a healthy live checkpoint, all as the owner.
func seedLiveFixture(t *testing.T) *liveFixture {
	t.Helper()
	f := &liveFixture{
		paymentFixture: seedPaymentFixture(t, "tron", "2b6653dc", liveTreasury, liveDeposit),
		accountID:      uuid.New(), otherChainID: uuid.New(),
	}
	if err := f.db.Raw(`SELECT coin_id FROM chain_assets WHERE id = ?`, f.assetID).
		Row().Scan(&f.coinID); err != nil {
		t.Fatalf("read the native coin: %v", err)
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

	mustExec(t, f.db, `
		INSERT INTO market_rate_provider_polls (provider, fence, next_poll_at, last_attempt_at)
		VALUES ('bitstamp', 1, now(), now())`)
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

func (f *liveFixture) reserve(t *testing.T, tx *gorm.DB, withdrawalID uuid.UUID, owner string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	write(t, tx, 1, `
		INSERT INTO withdrawal_reservations (
			id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id, purpose,
			amount, withdrawal_fencing_token, reservation_token, reserved_by
		) VALUES (?, ?, ?, ?, ?, 'principal', 1, 1, ?, ?)`,
		id, withdrawalID, f.accountID, f.blockchainID, f.assetID, uuid.New(), owner)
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

// A second customer of the network: its case stays open while the first one's closes.
func (f *liveFixture) secondDeposit(t *testing.T) uuid.UUID {
	t.Helper()
	walletID, depositID := uuid.New(), uuid.New()
	const address = "TConsoLiveTestSecondDepositAddr123"
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		SELECT ?, ?, meta_id, 2, 'm/44h/0h/0h/0/2' FROM wallets WHERE id = ?`, walletID, address, f.walletID)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id,
			actual_address_type, address, status, requested_by
		) VALUES (?, ?, ?, ?, 'default', ?, 'active', 'console live test')`,
		depositID, f.blockchainID, walletID, "customer-"+uuid.NewString()[:8], address)
	return depositID
}

// The reconciliation's upsert of a wallet's open gap.
func (f *liveFixture) gap(what string, deposit uuid.UUID, position int64, chain, ledger string) liveWrite {
	return liveWrite{what, testutil.PostgresRuntimeRole, func(t *testing.T, tx *gorm.DB) {
		write(t, tx, 1, `
			INSERT INTO deposit_gap_incidents (
				blockchain_id, deposit_wallet_id, chain_asset_id, kind, position, block_hash, chain_balance,
				ledger_balance, delta
			) VALUES (?, ?, ?, 'deposit_gap', ?, NULL, ?::numeric, ?::numeric, ?::numeric - ?::numeric)
			ON CONFLICT (deposit_wallet_id, chain_asset_id) WHERE status = 'open' DO UPDATE
			   SET position = EXCLUDED.position, block_hash = EXCLUDED.block_hash,
			       chain_balance = EXCLUDED.chain_balance, ledger_balance = EXCLUDED.ledger_balance,
			       delta = EXCLUDED.delta, last_seen_at = clock_timestamp()`,
			f.blockchainID, deposit, f.assetID, position, chain, ledger, chain, ledger)
	}}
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
	var transactionID, withdrawalID, sweepID, checkpointID, metaID, reservationID uuid.UUID
	var reconciliationID, reorgCaseID, runID uuid.UUID
	var reservingWithdrawal, reconcilingWithdrawal, reconcilingIntent, adjustmentAuditID uuid.UUID
	var incidentTransactionID, incidentID uuid.UUID
	var countPostingID, countAuditID, countConsoleAuditID uuid.UUID
	var arrivalID, openArrivalID, decisionAuditID, otherDeposit, shareTransactionID, askedWallet uuid.UUID
	var reorg struct {
		withdrawalID, intentID, transactionID, blockID uuid.UUID
		txHash, blockHash                              string
	}
	policy := func(minimum string) liveWrite {
		return liveWrite{"an operator sets a sweep policy of " + minimum, runtime, func(t *testing.T, tx *gorm.DB) {
			write(t, tx, 1, `
				INSERT INTO chain_sweep_policies (
					chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount, changed_by, change_reason
				) VALUES (?, ?, ?, 0, 'operator:live-test', 'console live test')
				ON CONFLICT (chain_asset_id) DO UPDATE
				   SET minimum_sweep_amount = EXCLUDED.minimum_sweep_amount,
				       retain_amount = EXCLUDED.retain_amount,
				       changed_by = EXCLUDED.changed_by, change_reason = EXCLUDED.change_reason`,
				f.assetID, f.blockchainID, minimum)
		}}
	}
	autoSweep := func(enabled bool) liveWrite {
		return liveWrite{fmt.Sprintf("an operator turns the network's auto sweep to %t", enabled), runtime,
			func(t *testing.T, tx *gorm.DB) {
				write(t, tx, 1, `
				INSERT INTO chain_sweep_switches (blockchain_id, enabled, changed_by, change_reason)
				VALUES (?, ?, 'operator:live-test', 'console live test')
				ON CONFLICT (blockchain_id) DO UPDATE
				   SET enabled = EXCLUDED.enabled, updated_at = clock_timestamp()`, f.blockchainID, enabled)
			}}
	}
	observe := func(price string) liveWrite {
		return liveWrite{"the collector records a price of " + price, runtime, func(t *testing.T, tx *gorm.DB) {
			write(t, tx, 1, `
				INSERT INTO market_rate_observations (
					coin_id, provider, instrument, price, source_updated_at, received_at
				) VALUES (?, 'bitstamp', 'LIVEUSD', ?, NULL, clock_timestamp())
				ON CONFLICT (coin_id, provider) DO UPDATE
				   SET instrument = EXCLUDED.instrument,
				       price = EXCLUDED.price, source_updated_at = EXCLUDED.source_updated_at,
				       received_at = EXCLUDED.received_at
				 WHERE market_rate_observations.received_at < EXCLUDED.received_at`, f.coinID, price)
		}}
	}
	sourceState := func(enabled bool, reason any) liveWrite {
		return liveWrite{fmt.Sprintf("an operator sets the source enabled=%t", enabled), runtime, func(t *testing.T, tx *gorm.DB) {
			write(t, tx, 1, `
				INSERT INTO market_rate_source_states (
					coin_id, provider, enabled, reason, peer_count, observed_price, peer_median, deviation_bps,
					changed_at, changed_by
				) VALUES (?, 'bitstamp', ?, ?, NULL, NULL, NULL, NULL, clock_timestamp(), 'operator:live-test')
				ON CONFLICT (coin_id, provider) DO UPDATE
				   SET enabled = EXCLUDED.enabled, reason = EXCLUDED.reason, peer_count = NULL,
				       observed_price = NULL, peer_median = NULL, deviation_bps = NULL,
				       changed_at = EXCLUDED.changed_at, changed_by = EXCLUDED.changed_by`,
				f.coinID, enabled, reason)
		}}
	}
	// The gate statement's upsert: the first refusal inserts, a later one renews refused_at.
	refuse := func(what string) liveWrite {
		return liveWrite{what, runtime, func(t *testing.T, tx *gorm.DB) {
			write(t, tx, 1, `
				INSERT INTO treasury_funding_refusals (blockchain_id, chain_asset_id) VALUES (?, ?)
				ON CONFLICT (blockchain_id, chain_asset_id) DO UPDATE SET refused_at = clock_timestamp()`,
				f.blockchainID, f.assetID)
		}}
	}
	// RecordReserve's upsert.
	reading := func(what string, balance int64, owners int, base, ledger int64) liveWrite {
		return liveWrite{what, runtime, func(t *testing.T, tx *gorm.DB) {
			write(t, tx, 1, `
				INSERT INTO xrpl_account_reserves (
					blockchain_id, account_address, xrp_balance_drops, owner_count,
					reserve_base_drops, reserve_increment_drops, observed_ledger, observed_at
				) VALUES (?, 'rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh', ?, ?, ?, 200000, ?, clock_timestamp())
				ON CONFLICT (blockchain_id, account_address) DO UPDATE
				   SET xrp_balance_drops = EXCLUDED.xrp_balance_drops, owner_count = EXCLUDED.owner_count,
				       reserve_base_drops = EXCLUDED.reserve_base_drops,
				       reserve_increment_drops = EXCLUDED.reserve_increment_drops,
				       observed_ledger = EXCLUDED.observed_ledger, observed_at = EXCLUDED.observed_at
				 WHERE EXCLUDED.observed_ledger >= xrpl_account_reserves.observed_ledger`,
				f.blockchainID, balance, owners, base, ledger)
		}}
	}

	// Record's upsert.
	custody := func(what string, position int64, balance string) liveWrite {
		return liveWrite{what, runtime, func(t *testing.T, tx *gorm.DB) {
			write(t, tx, 1, `
				INSERT INTO treasury_custody (blockchain_id, chain_asset_id, position, block_hash, source, treasury_balance)
				VALUES (?, ?, ?, NULL, 'node', ?::numeric)
				ON CONFLICT (blockchain_id, chain_asset_id) DO UPDATE
				   SET position = EXCLUDED.position, block_hash = EXCLUDED.block_hash, source = EXCLUDED.source,
				       treasury_balance = EXCLUDED.treasury_balance, read_at = clock_timestamp()
				 WHERE EXCLUDED.position >= treasury_custody.position`,
				f.blockchainID, f.assetID, position, balance)
		}}
	}
	// RecordTreasuryHeadroom's upsert, as a Tron or EVM payout lane writes it every cycle.
	headroom := func(what string, sun int64) liveWrite {
		return liveWrite{what, runtime, func(t *testing.T, tx *gorm.DB) {
			fee := big.NewInt(1_100_000)
			if err := outbound.RecordTreasuryHeadroom(context.Background(), tx, []outbound.TreasuryRead{
				{AssetID: f.assetID, Atomic: big.NewInt(sun), Fee: fee}}, nil, fee); err != nil {
				t.Fatalf("record what the treasury can fund: %v", err)
			}
		}}
	}
	evaluate := func(tx *gorm.DB, t *testing.T) {
		write(t, tx, 1, `
			UPDATE treasury_custody
			   SET evaluated_at = clock_timestamp(), unsettled_reason = NULL, treasury_counted = 5
			 WHERE blockchain_id = ? AND chain_asset_id = ? AND position = 101`, f.blockchainID, f.assetID)
	}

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
			table: "withdrawal_reservations",
			setup: func(t *testing.T) { reservingWithdrawal = f.signingWithdrawal(t, "reserver-live-test") },
			changes: []liveWrite{
				{"a hold is taken", runtime, func(t *testing.T, tx *gorm.DB) {
					reservationID = f.reserve(t, tx, reservingWithdrawal, "reserver-live-test")
				}},
				{"the hold is released", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						UPDATE withdrawal_reservations
						   SET status = 'released', release_reason_code = 'console_live_test',
						       released_by = 'reserver-live-test', terminal_at = clock_timestamp(),
						       updated_at = clock_timestamp()
						 WHERE id = ? AND status = 'active'`, reservationID)
				}},
			},
		},
		{
			table: "ledger_postings",
			setup: func(t *testing.T) { adjustmentAuditID = f.adjustmentAudit(t) },
			changes: []liveWrite{
				{"an operator adjustment posts", runtime, func(t *testing.T, tx *gorm.DB) {
					f.adjust(t, tx, "1", adjustmentAuditID)
				}},
			},
		},
		{
			table: "outbound_reconciliation_cases",
			setup: func(t *testing.T) {
				reconcilingWithdrawal = f.signingWithdrawal(t, "reconciler-live-test")
				reconcilingIntent = f.signIntent(t, reconcilingWithdrawal, "reconciler-live-test", tronHash())
			},
			changes: []liveWrite{
				{"a case opens", runtime, func(t *testing.T, tx *gorm.DB) {
					reconciliationID = uuid.New()
					write(t, tx, 1, `
						INSERT INTO outbound_reconciliation_cases (
							id, blockchain_id, withdrawal_id, signed_transaction_intent_id, reason_code, created_by
						) VALUES (?, ?, ?, ?, 'broadcast_outcome_unknown', 'console-live-test')`,
						reconciliationID, f.blockchainID, reconcilingWithdrawal, reconcilingIntent)
				}},
				{"the lane claims it", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						UPDATE outbound_reconciliation_cases
						   SET status = 'running', attempt_count = attempt_count + 1, next_attempt_at = NULL,
						       last_attempt_at = clock_timestamp(), lease_owner = 'reconciler-live-test',
						       lease_acquired_at = clock_timestamp(),
						       lease_expires_at = clock_timestamp() + interval '5 minutes',
						       lease_fencing_token = lease_fencing_token + 1, updated_at = clock_timestamp()
						 WHERE id = ? AND status IN ('pending', 'retry')`, reconciliationID)
				}},
			},
			bookkeeping: &liveWrite{"a lease renewal", runtime, func(t *testing.T, tx *gorm.DB) {
				write(t, tx, 1, `
					UPDATE outbound_reconciliation_cases
					   SET lease_expires_at = GREATEST(lease_expires_at, clock_timestamp() + interval '10 minutes'),
					       updated_at = clock_timestamp()
					 WHERE id = ? AND status = 'running' AND lease_owner = 'reconciler-live-test'`, reconciliationID)
			}},
		},
		{
			table: "deposit_wallets",
			setup: func(t *testing.T) {
				askedWallet = uuid.New()
				mustExec(t, f.db, `
					INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
					SELECT ?, 'TConsoLiveTestAskedAddress12345678', meta_id, 3, 'm/44h/0h/0h/0/3' FROM wallets WHERE id = ?`,
					askedWallet, f.walletID)
			},
			changes: []liveWrite{
				{"a customer asks for an address", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, actual_address_type, address,
							requested_by)
						VALUES (?, ?, ?, ?, 'default', 'TConsoLiveTestAskedAddress12345678', 'console-live-test')`,
						uuid.New(), f.blockchainID, askedWallet, "customer-"+uuid.NewString()[:8])
				}},
				{"its history completes", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						UPDATE deposit_wallets
						   SET history_sync_status = 'completed', history_sync_completed_at = clock_timestamp(),
						       updated_at = clock_timestamp()
						 WHERE id = ? AND history_sync_status = 'pending'`, f.depositID)
				}},
			},
			bookkeeping: &liveWrite{"an enrollment retry", runtime, func(t *testing.T, tx *gorm.DB) {
				write(t, tx, 1, `
					UPDATE deposit_wallets
					   SET history_enrollment_attempts = history_enrollment_attempts + 1, updated_at = clock_timestamp()
					 WHERE id = ?`, f.depositID)
			}},
		},
		{
			table: "wallet_meta",
			setup: func(t *testing.T) {
				testutil.BindTreasury(t, f.db, f.otherChainID, liveTreasury)
				testutil.MustExec(t, f.db, `
					INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
					VALUES (gen_random_uuid(), 'admin_user', 'console-live-test', 'admin_console.treasury.start_over',
					        'blockchain', ?, '{"reason": "the treasury the console lists moved"}', clock_timestamp())`,
					f.otherChainID.String())
			},
			changes: []liveWrite{
				{"a network gets its custody root", runtime, func(t *testing.T, tx *gorm.DB) {
					metaID = uuid.New()
					write(t, tx, 1, `
						INSERT INTO wallet_meta (id, blockchain_id) VALUES (?, ?)`, metaID, f.otherChainID)
				}},
				{"its treasury moves before its history is read", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						SELECT public.rebind_chain_signer_binding(?, 'local', 'bip44', 195, 'TConsoLiveTestMovedTreasury1234567',
						       'm/44''/195''/0''/0/1', 'console-live-test', 'the treasury the console lists moved', id)
						  FROM audit_events LIMIT 1`, f.otherChainID)
				}},
				{"its history completes", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						UPDATE wallet_meta
						   SET history_sync_status = 'completed', history_sync_completed_at = clock_timestamp()
						 WHERE id = ? AND history_sync_status = 'pending'`, metaID)
				}},
			},
			bookkeeping: &liveWrite{"an address index is taken", runtime, func(t *testing.T, tx *gorm.DB) {
				write(t, tx, 1, `UPDATE wallet_meta SET last_index = last_index + 1 WHERE id = ?`, metaID)
			}},
		},
		{
			table: "chain_assets",
			changes: []liveWrite{
				{"a network is provisioned", runtime, func(t *testing.T, tx *gorm.DB) {
					if err := provisioning.Seed(context.Background(), tx, []provisioning.Network{{
						BlockchainID: f.otherChainID, Namespace: "tron", Reference: "c0ffee01",
						NativeDecimals: 6, RequiredConfirmations: 2,
						ProvisioningReason: "console live test", VerificationSource: "test",
					}}, "console-live-test"); err != nil {
						t.Fatalf("provision the other network: %v", err)
					}
				}},
				{"deposits close on it", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						UPDATE chain_assets SET deposit_enabled = false, updated_at = clock_timestamp()
						 WHERE blockchain_id = ?`, f.otherChainID)
				}},
			},
		},
		{
			table: "chain_sweep_policies",
			changes: []liveWrite{
				policy("1"),
				policy("2"),
				{"an operator switches it off", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `UPDATE chain_sweep_policies SET enabled = false, updated_at = clock_timestamp()
						WHERE chain_asset_id = ?`, f.assetID)
				}},
			},
		},
		{
			table:   "chain_sweep_switches",
			changes: []liveWrite{autoSweep(false), autoSweep(true)},
		},
		{
			table: "bitcoin_sweep_runs",
			changes: []liveWrite{
				{"a sweep run is queued", runtime, func(t *testing.T, tx *gorm.DB) {
					runID = uuid.New()
					write(t, tx, 1, `
						INSERT INTO bitcoin_sweep_runs (id, blockchain_id, chain_asset_id, treasury_address, next_attempt_at, created_by)
						VALUES (?, ?, ?, ?, clock_timestamp(), 'console-live-test')`,
						runID, f.blockchainID, f.assetID, liveTreasury)
				}},
				{"the lane claims it", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						UPDATE bitcoin_sweep_runs
						   SET status = 'signing', next_attempt_at = NULL, lease_owner = 'sweeper-live-test',
						       lease_acquired_at = clock_timestamp(),
						       lease_expires_at = clock_timestamp() + interval '5 minutes',
						       lease_fencing_token = lease_fencing_token + 1, attempt_count = attempt_count + 1,
						       last_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
						 WHERE id = ? AND status = 'queued'`, runID)
				}},
			},
			bookkeeping: &liveWrite{"a lease extension", runtime, func(t *testing.T, tx *gorm.DB) {
				write(t, tx, 1, `
					UPDATE bitcoin_sweep_runs
					   SET lease_expires_at = lease_expires_at + interval '1 minute', updated_at = clock_timestamp()
					 WHERE id = ? AND status = 'signing'`, runID)
			}},
		},
		{
			table: "market_rate_provider_polls",
			changes: []liveWrite{
				{"a provider's first poll is claimed", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						INSERT INTO market_rate_provider_polls (provider, fence, lease_expires_at, next_poll_at, last_attempt_at)
						VALUES ('kraken', 1, now() + interval '1 minute', now(), now())
						ON CONFLICT (provider) DO UPDATE
						   SET fence = market_rate_provider_polls.fence + 1,
						       lease_expires_at = EXCLUDED.lease_expires_at,
						       next_poll_at = EXCLUDED.next_poll_at, last_attempt_at = EXCLUDED.last_attempt_at`)
				}},
				{"the poll succeeds", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						UPDATE market_rate_provider_polls
						   SET lease_expires_at = NULL,
						       next_poll_at = GREATEST(next_poll_at, clock_timestamp() + interval '1 minute'),
						       last_success_at = clock_timestamp(), last_error_code = NULL, consecutive_failures = 0
						 WHERE provider = 'kraken'`)
				}},
			},
			bookkeeping: &liveWrite{"the poll's progress cursor moves", runtime, func(t *testing.T, tx *gorm.DB) {
				write(t, tx, 1, `
					UPDATE market_rate_provider_polls SET last_coin_code = 'loc', lease_expires_at = lease_expires_at
					 WHERE provider = 'kraken'`)
			}},
		},
		{
			table:   "market_rate_observations",
			changes: []liveWrite{observe("1.5"), observe("1.6")},
		},
		{
			table:   "market_rate_source_states",
			changes: []liveWrite{sourceState(false, "operator paused"), sourceState(true, nil)},
		},
		{
			table: "treasury_incidents",
			setup: func(t *testing.T) {
				incidentTransactionID = f.recordTransaction(t, f.db, "detected", tronHash())
			},
			changes: []liveWrite{
				{"the confirmation worker raises an incident", runtime, func(t *testing.T, tx *gorm.DB) {
					incidentID = uuid.New()
					write(t, tx, 1, `
						INSERT INTO treasury_incidents (
							id, blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind
						) VALUES (?, ?, ?, ?, ?, -1.5, 'outside_outflow')`,
						incidentID, f.blockchainID, incidentTransactionID, f.walletID, f.assetID)
				}},
				{"an operator acknowledges it", admin, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						UPDATE treasury_incidents
						   SET acknowledged_at = clock_timestamp(), acknowledged_by = 'operator-live-test',
						       acknowledgement_reason = 'the older deployment moved it'
						 WHERE id = ? AND acknowledged_at IS NULL`, incidentID)
				}},
			},
		},
		{
			table: "treasury_funding_gates",
			changes: []liveWrite{
				{"the confirmation worker opens a gate", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						INSERT INTO treasury_funding_gates (blockchain_id, chain_asset_id, opened_position)
						VALUES (?, ?, 100) ON CONFLICT (blockchain_id, chain_asset_id) DO NOTHING`,
						f.blockchainID, f.assetID)
				}},
			},
		},
		{
			table:   "treasury_funding_refusals",
			changes: []liveWrite{refuse("the confirmation worker refuses a catch-up over the cap")},
			// Still over the cap: the page's reason does not move.
			bookkeeping: &liveWrite{"the hourly recount renews the refusal", runtime, refuse("").apply},
		},
		{
			table: "node_read_modes",
			changes: []liveWrite{
				{"a plan's refusal turns cheap reads on", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						INSERT INTO node_read_modes (blockchain_id, credits_per_second, reason)
						VALUES (?, 500, 'per_second_limit')`, f.blockchainID)
				}},
				{"an operator asks for a check", admin, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						UPDATE node_read_modes SET check_requested_at = clock_timestamp(),
						       check_requested_by = 'operator-live-test'
						 WHERE blockchain_id = ?`, f.blockchainID)
				}},
				{"full reads return", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `DELETE FROM node_read_modes WHERE blockchain_id = ?`, f.blockchainID)
				}},
			},
		},
		{
			table: "xrpl_account_reserves",
			changes: []liveWrite{
				reading("the payout lane records the treasury's reading", 25_000_000, 0, 10_000_000, 100),
				reading("the treasury's balance moves", 24_000_000, 0, 10_000_000, 101),
				reading("the treasury adds a trust line", 24_000_000, 1, 10_000_000, 102),
				reading("the network lowers its base reserve", 24_000_000, 1, 1_000_000, 103),
			},
			bookkeeping: &liveWrite{"a later reading of the same account", runtime,
				reading("", 24_000_000, 1, 1_000_000, 104).apply},
		},
		{
			table: "treasury_custody",
			changes: []liveWrite{
				custody("a reader records the treasury", 100, "6"),
				custody("a newer reading", 101, "7"),
				{"the confirmation worker evaluates it", runtime, func(t *testing.T, tx *gorm.DB) { evaluate(tx, t) }},
			},
			bookkeeping: &liveWrite{"the same reading, read and evaluated again", runtime, func(t *testing.T, tx *gorm.DB) {
				custody("", 101, "7").apply(t, tx)
				evaluate(tx, t)
			}},
		},
		{
			table: "treasury_counts",
			setup: func(t *testing.T) {
				countAuditID, countConsoleAuditID, countPostingID = uuid.New(), uuid.New(), uuid.New()
				mustExec(t, f.db, `
					INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
					VALUES (?, 'admin_user', 'operator:live-test', 'treasury.count', 'chain_asset', ?, clock_timestamp()),
					       (?, 'admin_user', 'operator-live-test', 'admin_console.treasury.count', 'chain_asset', ?,
					        clock_timestamp())`,
					countAuditID, f.assetID.String(), countConsoleAuditID, f.assetID.String())
				mustExec(t, f.db, `
					INSERT INTO ledger_postings (
						id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
						role, source_type, audit_event_id, created_by, effective_at
					) VALUES (?, ?, ?, ?, 'credit', 2, 'adjustment', 'operator_adjustment', ?, 'operator-live-test',
					          clock_timestamp())`,
					countPostingID, f.accountID, f.blockchainID, f.assetID, countAuditID)
			},
			changes: []liveWrite{
				{"the Count records a count", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						INSERT INTO treasury_counts (
							blockchain_id, chain_asset_id, position, custody_balance, counted, gap, posting_id,
							audit_event_id, console_audit_event_id, reason, created_by
						) VALUES (?, ?, 101, 7, 5, 2, ?, ?, ?, 'topped up by hand', 'operator-live-test')`,
						f.blockchainID, f.assetID, countPostingID, countAuditID, countConsoleAuditID)
				}},
			},
		},
		{
			table: "treasury_payout_headroom",
			changes: []liveWrite{
				headroom("a payout lane records what its treasury can fund", 3_000_000),
				headroom("the treasury is refilled", 9_000_000),
			},
			bookkeeping: &liveWrite{"the same reading, recorded again", runtime, headroom("", 9_000_000).apply},
		},
		{
			// The Cases badge's arrivals: one stays open for the follow that changes nothing.
			table: "unrequested_arrival_incidents",
			setup: func(t *testing.T) {
				otherDeposit, openArrivalID, decisionAuditID = f.secondDeposit(t), uuid.New(), uuid.New()
				mustExec(t, f.db, `
					INSERT INTO unrequested_arrival_incidents (id, blockchain_id, deposit_wallet_id, chain_asset_id, amount)
					VALUES (?, ?, ?, ?, 1)`, openArrivalID, f.blockchainID, otherDeposit, f.assetID)
				mustExec(t, f.db, `
					INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
					VALUES (?, 'admin_user', 'operator:live-test', 'unrequested_arrival.accept', 'unrequested_arrival_incident', ?,
					        clock_timestamp())`, decisionAuditID, uuid.NewString())
			},
			changes: []liveWrite{
				{"the confirmation worker raises an arrival", runtime, func(t *testing.T, tx *gorm.DB) {
					arrivalID = uuid.New()
					write(t, tx, 1, `
						INSERT INTO unrequested_arrival_incidents (id, blockchain_id, deposit_wallet_id, chain_asset_id, amount)
						VALUES (?, ?, ?, ?, 2)`, arrivalID, f.blockchainID, f.depositID, f.assetID)
				}},
				{"more of it arrives", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						UPDATE unrequested_arrival_incidents SET amount = 3, last_seen_at = clock_timestamp()
						 WHERE id = ? AND status = 'open'`, arrivalID)
				}},
				{"an operator accepts it", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						UPDATE unrequested_arrival_incidents
						   SET status = 'accepted', amount = 3, closed_at = clock_timestamp(), decided_by = 'operator-live-test',
						       decision_reason = 'the customer asked for it', audit_event_id = ?
						 WHERE id = ? AND status = 'open'`, decisionAuditID, arrivalID)
				}},
			},
			bookkeeping: &liveWrite{"a follow that finds the amount unchanged", runtime, func(t *testing.T, tx *gorm.DB) {
				write(t, tx, 1, `
					UPDATE unrequested_arrival_incidents SET amount = amount, last_seen_at = clock_timestamp()
					 WHERE id = ? AND status = 'open'`, openArrivalID)
			}},
		},
		{
			table: "unrequested_arrival_payments",
			setup: func(t *testing.T) {
				mustExec(t, f.db, `
					INSERT INTO unrequested_arrival_payments (incident_id, chain_transaction_id, amount) VALUES (?, ?, 1)`,
					openArrivalID, uuid.New())
			},
			changes: []liveWrite{
				{"a payment adds its share", runtime, func(t *testing.T, tx *gorm.DB) {
					shareTransactionID = uuid.New()
					write(t, tx, 1, `
						INSERT INTO unrequested_arrival_payments (incident_id, chain_transaction_id, amount) VALUES (?, ?, 1)`,
						openArrivalID, shareTransactionID)
				}},
				{"its share grows", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						INSERT INTO unrequested_arrival_payments (incident_id, chain_transaction_id, amount) VALUES (?, ?, 2)
						ON CONFLICT (incident_id, chain_transaction_id) DO UPDATE SET amount = EXCLUDED.amount`,
						openArrivalID, shareTransactionID)
				}},
				{"the follow forgets it", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						DELETE FROM unrequested_arrival_payments WHERE incident_id = ? AND chain_transaction_id = ?`,
						openArrivalID, shareTransactionID)
				}},
			},
			bookkeeping: &liveWrite{"a share written again unchanged", runtime, func(t *testing.T, tx *gorm.DB) {
				write(t, tx, 1, `
					INSERT INTO unrequested_arrival_payments (incident_id, chain_transaction_id, amount)
					SELECT incident_id, chain_transaction_id, amount FROM unrequested_arrival_payments WHERE incident_id = ?
					ON CONFLICT (incident_id, chain_transaction_id) DO UPDATE SET amount = EXCLUDED.amount`, openArrivalID)
			}},
		},
		{
			// The Cases badge's deposit gaps: the second customer's stays open for the reading that moves only its block.
			table: "deposit_gap_incidents",
			setup: func(t *testing.T) { f.gap("", otherDeposit, 100, "5", "4").apply(t, f.db) },
			changes: []liveWrite{
				f.gap("the reconciliation finds more on chain than the ledger counts", f.depositID, 100, "5", "4"),
				f.gap("the next reading finds more still", f.depositID, 101, "6", "4"),
				{"a reading that agrees resolves it", runtime, func(t *testing.T, tx *gorm.DB) {
					write(t, tx, 1, `
						UPDATE deposit_gap_incidents SET status = 'resolved', closed_at = clock_timestamp()
						 WHERE deposit_wallet_id = ? AND chain_asset_id = ? AND status = 'open'`, f.depositID, f.assetID)
				}},
			},
			bookkeeping: &liveWrite{"the same gap read at a later block", runtime, func(t *testing.T, tx *gorm.DB) {
				f.gap("", otherDeposit, 102, "5", "4").apply(t, tx)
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
		{
			// Last: the case freezes the ledger account the holds above draw on.
			table: "outbound_canonical_reorg_cases",
			setup: func(t *testing.T) {
				reorg.withdrawalID = f.signingWithdrawal(t, "reorg-signer-live-test")
				f.reserve(t, f.db, reorg.withdrawalID, "reorg-signer-live-test")
				reorg.txHash, reorg.blockHash = tronHash(), tronHash()
				reorg.intentID = f.signIntent(t, reorg.withdrawalID, "reorg-signer-live-test", reorg.txHash)
				write(t, f.db, 1, `
					UPDATE withdrawals
					   SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
					       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
					       updated_at = clock_timestamp()
					 WHERE id = ? AND status = 'signing'`, reorg.txHash, reorg.withdrawalID)
				reorg.transactionID = f.recordTransaction(t, f.db, "reverted", reorg.txHash)
				reorg.blockID = uuid.New()
				write(t, f.db, 1, `
					INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, status, parent_hash, block_time)
					VALUES (?, ?, 90, ?, 'orphaned', 'fixture-parent', now())`, reorg.blockID, f.blockchainID, reorg.blockHash)
			},
			changes: []liveWrite{
				{"the confirmation worker opens a reorg case", runtime, func(t *testing.T, tx *gorm.DB) {
					reorgCaseID = uuid.New()
					write(t, tx, 1, `
						INSERT INTO outbound_canonical_reorg_cases (
							id, withdrawal_id, blockchain_id, chain_asset_id, chain_transaction_id,
							signed_transaction_intent_id, generation, tx_hash, former_withdrawal_status,
							former_transaction_state, former_inclusion_block_id, former_inclusion_position,
							former_inclusion_block_hash
						) VALUES (?, ?, ?, ?, ?, ?, 1, ?, 'broadcast', 'detected', ?, 90, ?)`,
						reorgCaseID, reorg.withdrawalID, f.blockchainID, f.assetID, reorg.transactionID,
						reorg.intentID, reorg.txHash, reorg.blockID, reorg.blockHash)
					write(t, tx, 1, `
						UPDATE ledger_accounts
						   SET status = 'frozen', status_reason_code = 'outbound_canonical_reorg',
						       lock_version = lock_version + 1, updated_at = clock_timestamp()
						 WHERE id = ? AND status = 'active'`, f.accountID)
					write(t, tx, 1, `
						INSERT INTO outbound_canonical_reorg_account_fences (
							case_id, ledger_account_id, blockchain_id, chain_asset_id, purpose
						) VALUES (?, ?, ?, ?, 'principal')`, reorgCaseID, f.accountID, f.blockchainID, f.assetID)
				}},
			},
		},
	}
}

// Rolled back: silent. Committed: exactly one {"t": table}, and not before COMMIT. Bookkeeping: silent.
func TestEveryConsoleTableNotifiesOnceAfterCommitAndNeverForBookkeeping(t *testing.T) {
	f := seedLiveFixture(t)
	listener := listenAsTheConsole(t, f.db)
	cases := liveTables(f)

	var covered []string
	for _, c := range cases {
		covered = append(covered, c.table)
	}
	slices.Sort(covered)
	if want := notifyingTables(t, f.db); !slices.Equal(covered, want) {
		t.Fatalf("cases cover %q, but the tables that notify are %q", covered, want)
	}

	for _, c := range cases {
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
