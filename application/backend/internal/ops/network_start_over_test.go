package ops

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// What starting a network over leaves of it, by table: the network itself with its settings and treasury, its removed
// payout's reference and webhook event, and the audit rows. Every other row of it goes, in whatever table it is.
var startOverKeeps = map[string]int64{
	"coins": 1, "chains": 1, "blockchains": 1,
	"asset_allowlist_revisions": 1, "chain_assets": 1, "chain_runtime_identities": 1,
	"chain_signer_binding_revisions": 1, "chain_signer_bindings": 1, "chain_sweep_policies": 1,
	"chain_sweep_switches": 1, "confirmation_policies": 1, "confirmation_policy_heads": 1, "evm_fee_policies": 1,
	"wallet_meta": 1, "wallets": 1, "retired_payout_references": 1, "outbox_events": 1, "audit_events": 3,
}

type startOverNetwork struct {
	id, asset, meta, deposit uuid.UUID
	payoutReference          string
}

// A Tron network with a row in most of what a running network writes: its root and wallets, a customer address and
// the deposit credited to it, the ledger's account and posting, a failed payout, a history walk, the
// treasury's readings, every setting an operator makes, and a row in each table that names the network only by a key.
func seedStartOverNetwork(t *testing.T, db *gorm.DB) startOverNetwork {
	t.Helper()
	id, asset := seedTronNetwork(t, db)
	n := startOverNetwork{id: id, asset: asset, meta: uuid.New(), deposit: uuid.New()}
	suffix := id.String()[:8]
	customer, main := "TCustomer"+suffix, uuid.New()
	n.payoutReference = "payout-" + suffix
	exec := func(query string, args ...any) { t.Helper(); testutil.MustExec(t, db, query, args...) }
	exec(`
		INSERT INTO chain_signer_bindings (blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
			main_derivation_path, activated_at, created_by, change_reason, created_at)
		VALUES (?, 'local', 'bip44', 195, ?, 'm/44''/195''/0''/0/0', now(), 'application:first-start',
			'initial Tron custody binding', now())`, id, tronTreasury)
	exec(`INSERT INTO wallet_meta (id, blockchain_id, last_index) VALUES (?, ?, 1)`, n.meta, id)
	exec(`
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44''/195''/0''/0/0', now(), now()), (?, ?, ?, 1, 'm/44''/195''/0''/0/1', now(), now())`,
		main, tronTreasury, n.meta, n.deposit, customer, n.meta)
	exec(`
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type, address, status, requested_by, history_sync_status, history_sync_completed_at
		) VALUES (?, ?, ?, 'customer-1', 'default', ?, 'active', 'start over test', 'completed',
		          now())`, n.deposit, id, n.deposit, customer)
	hash := func(position int) string { return fmt.Sprintf("%s%056d", suffix, position) }
	for position := 4; position <= 5; position++ {
		exec(`
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
			VALUES (?, ?, ?, ?, ?, now(), 'canonical')`, uuid.New(), id, position, hash(position),
			hash(position-1))
	}
	transaction := uuid.New()
	exec(`
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			effective_policy_id, effective_policy_version, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position, confirmed_at,
			confirmation_calculated_at, scanner_stale, scanner_lag, created_at, updated_at
		) SELECT ?, block.blockchain_id, ?, block.id, block.position, block.block_hash, 'confirmed', true,
		         head.policy_id, policy.version, 1, 1, 0, 100, block.position, now(), now(), false, 0, now(), now()
		    FROM chain_blocks AS block
		    JOIN confirmation_policy_heads AS head ON head.blockchain_id = block.blockchain_id
		    JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		   WHERE block.blockchain_id = ? AND block.position = 4`, transaction, hash(40), id)
	pending := seedDetectedPayment(t, db, id, hash(50))
	for i, payment := range []uuid.UUID{transaction, pending} {
		event := uuid.New()
		exec(`
			INSERT INTO chain_events (
				id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind,
				source, status, finality, allowlist_revision, event_time
			) SELECT ?, block.blockchain_id, block.id, block.position, block.block_hash, payment.id,
			         'start-over:' || payment.tx_hash, payment.tx_hash, 'transfer', 'node', 'canonical',
			         CASE payment.state WHEN 'confirmed' THEN 'confirmed' ELSE 'provisional' END, 1, now()
			    FROM chain_blocks AS block, chain_transactions AS payment
			   WHERE block.blockchain_id = ? AND block.position = ? AND payment.id = ?`, event, id, 4+i, payment)
		exec(`
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
			) VALUES (?, ?, ?, 'to', 0, ?, ?, 5, '5', 'balance_delta')`, uuid.New(), id, event, asset, customer)
	}
	// Keyed to the network by its asset alone.
	exec(`INSERT INTO own_spend_verdicts (chain_transaction_id, chain_asset_id, sent_by_own_wallet) VALUES (?, ?, false)`,
		transaction, asset)
	account, audit, posting, payout := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id, status, metadata)
		VALUES (?, ?, ?, 'active', '{}'::jsonb)`, account, id, asset)
	exec(`
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'system', 'start-over-test', 'balance.seed', 'ledger_account', ?, '{}'::jsonb, now())`,
		audit, account.String())
	exec(`
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
			source_type, audit_event_id, created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, 'credit', 100, 'adjustment', 'operator_adjustment', ?, 'start-over-test',
		          now(), now())`, posting, account, id, asset, audit)
	exec(`
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount, destination_type,
			destination_address, fee_policy, status, requested_by, external_id, completed_at, next_attempt_at, failure_code,
			failure_message) VALUES (?, ?, ?, 1.5, 'address', 'TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio', 'normal', 'failed',
		          'start-over-test', ?, now(), NULL, 'test_failed', 'failed for the test')`,
		payout, id, asset, n.payoutReference)
	exec(`INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, changed_by, change_reason)
		VALUES (?, ?, 1, 'start-over-test', 'a setting')`, asset, id)
	exec(`INSERT INTO chain_sweep_switches (blockchain_id, enabled, changed_by, change_reason)
		VALUES (?, false, 'start-over-test', 'a setting')`, id)
	exec(`INSERT INTO evm_fee_policies (blockchain_id, revision, gas_headroom_bps, base_fee_headroom_bps,
			slow_fee_multiplier_bps, normal_fee_multiplier_bps, fast_fee_multiplier_bps, maximum_gas_limit,
			maximum_fee_per_gas_atomic, maximum_total_fee_atomic, created_by, change_reason)
		VALUES (?, 1, 10000, 10000, 10000, 10000, 10000, 1, 1, 1, 'start-over-test', 'a setting')`, id)
	exec(`INSERT INTO deposit_balance_read_failures (deposit_wallet_id, failed_at) VALUES (?, now())`, n.deposit)
	exec(`INSERT INTO pending_own_spend_verdicts (chain_transaction_id, verdicts)
		VALUES (?, jsonb_build_object(?::text, false))`, pending, asset)
	exec(`INSERT INTO repeated_payout_releases (withdrawal_id, chain_transaction_id, audit_event_id) VALUES (?, ?, ?)`,
		payout, transaction, audit)
	seedReorgPosting(t, db, payout, transaction, posting)
	exec(`
		INSERT INTO treasury_custody (blockchain_id, chain_asset_id, position, source, treasury_balance)
		VALUES (?, ?, 7, 'node', 100)`, id, asset)
	exec(`INSERT INTO treasury_payout_headroom (blockchain_id, chain_asset_id, fundable, covered) VALUES (?, ?, 1, 2)`,
		id, asset)
	exec(`
		INSERT INTO deposit_balance_readings (deposit_wallet_id, chain_asset_id, blockchain_id, from_position, to_position,
			block_hash, balance, read_at)
		VALUES (?, ?, ?, 5, 5, ?, 5, now())`, n.deposit, asset, id, hash(5))
	// Where the block prune stopped goes with the blocks: the next prune walks from the oldest again.
	exec(`INSERT INTO chain_blocks_retention_cursors (blockchain_id, examined_position, examined_hash, kept)
		VALUES (?, 5, ?, 1)`, id, hash(5))
	// A job and its asset snapshot land together.
	job := uuid.New()
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO history_backfill_jobs (
				id, wallet_id, blockchain_id, deposit_wallet_id, provider, stream, generation, frozen_upper_boundary,
				opaque_cursor, allowlist_revision, status, attempt_count, delivery_count, max_attempts, created_at
			) VALUES (?, ?, ?, NULL, 'tronscan', 'tron_transactions', 1, '{"position": 1}'::jsonb, '{}'::jsonb, 1,
			          'pending', 0, 0, 4, now())`, job, main, id).Error; err != nil {
			return err
		}
		return tx.Exec(`
			INSERT INTO history_backfill_job_assets (history_backfill_job_id, deposit_wallet_id, blockchain_id,
				chain_asset_id)
			VALUES (?, NULL, ?, ?)`, job, id, asset).Error
	}); err != nil {
		t.Fatalf("seed the treasury's walk: %v", err)
	}
	return n
}

// A payment no block confirms yet.
func seedDetectedPayment(t *testing.T, db *gorm.DB, network uuid.UUID, hash string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (id, blockchain_id, tx_hash, state, effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
			confirmation_calculated_at, scanner_stale, scanner_lag, created_at, updated_at)
		SELECT ?, blockchain_id, ?, 'detected', policy_id, policy_version, 1, 0, 1, 0, now(), false, 0, now(), now()
		  FROM confirmation_policy_heads WHERE blockchain_id = ?`, id, hash, network)
	return id
}

// A reorg case of the payout, with the posting it links. The guards of both tables want a real reorg, so they are off.
func seedReorgPosting(t *testing.T, db *gorm.DB, payout, transaction, posting uuid.UUID) {
	t.Helper()
	intent, reorg := uuid.New(), uuid.New()
	testutil.WithTriggersDisabled(t, db, "signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation,
				withdrawal_fencing_token, protocol, protocol_identity, tx_hash, signed_transaction_bytes,
				signed_transaction_sha256, signer_key_reference, signed_by, signed_at, tron_expiration)
			SELECT ?, payout.id, payout.blockchain_id, payout.chain_asset_id, 1, 1, 'tron', '{}'::jsonb, landed.tx_hash,
			       landed.tx_hash::bytea, sha256(landed.tx_hash::bytea), 'test-key', 'start-over-test', now(), now()
			  FROM withdrawals AS payout, chain_transactions AS landed WHERE payout.id = ? AND landed.id = ?`,
			intent, payout, transaction)
	})
	testutil.WithTriggersDisabled(t, db, "outbound_canonical_reorg_cases", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO outbound_canonical_reorg_cases (id, withdrawal_id, blockchain_id, chain_asset_id,
				chain_transaction_id, signed_transaction_intent_id, generation, status, tx_hash,
				former_withdrawal_status, former_transaction_state, former_inclusion_block_id,
				former_inclusion_position, former_inclusion_block_hash, reappeared_at, resolved_at)
			SELECT ?, intent.withdrawal_id, intent.blockchain_id, intent.chain_asset_id, landed.id, intent.id, 1,
			       'resolved', landed.tx_hash, 'failed', 'confirmed', landed.inclusion_block_id,
			       landed.inclusion_position, landed.inclusion_block_hash, now(), now()
			  FROM signed_transaction_intents AS intent, chain_transactions AS landed
			 WHERE intent.id = ? AND landed.id = ?`, reorg, intent, transaction)
	})
	testutil.WithTriggersDisabled(t, db, "outbound_canonical_reorg_posting_links", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `INSERT INTO outbound_canonical_reorg_posting_links (case_id, posting_id, role)
			VALUES (?, ?, 'orphan_reversal')`, reorg, posting)
	})
}

type tableRow struct{ table, row string }

// Every row of every table of the schema, whole.
func everyRow(t *testing.T, db *gorm.DB) map[tableRow]bool {
	t.Helper()
	var tables []string
	if err := db.Raw(`SELECT relname FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'r'`).
		Scan(&tables).Error; err != nil {
		t.Fatal(err)
	}
	held := map[tableRow]bool{}
	for _, table := range tables {
		var rows []string
		if err := db.Raw(fmt.Sprintf(`SELECT ROW(entry.*)::text FROM public.%q AS entry`, table)).Scan(&rows).Error; err != nil {
			t.Fatalf("read %s: %v", table, err)
		}
		for _, row := range rows {
			held[tableRow{table, row}] = true
		}
	}
	return held
}

// How many rows of each table are in held and not in without.
func rowsBeside(held, without map[tableRow]bool) map[string]int64 {
	counts := map[string]int64{}
	for row := range held {
		if !without[row] {
			counts[row.table]++
		}
	}
	return counts
}

func userTriggers(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var triggers []string
	if err := db.Raw(`
		SELECT tgrelid::regclass::text || '.' || tgname || '=' || tgenabled::text FROM pg_trigger
		 WHERE NOT tgisinternal ORDER BY 1`).Scan(&triggers).Error; err != nil {
		t.Fatal(err)
	}
	return triggers
}

// The proof on a built database: with one network seeded, another is seeded and started over, and every table holds what
// it held before but for what startOverKeeps names. A removed payout's reference stays taken and every guard is on.
func TestStartingOverRemovesEveryRowOfTheNetworkAndNoOtherNetworksRow(t *testing.T) {
	db := testutilDB(t)
	kept := seedStartOverNetwork(t, db)
	before := everyRow(t, db)
	gone := seedStartOverNetwork(t, db)
	held := rowsBeside(everyRow(t, db), before)

	// A table with neither column is found by no rule: purge_network_data lists it, or its key takes its rows along.
	var keyed []string
	if err := db.Raw(`
		WITH named AS (SELECT DISTINCT attrelid FROM pg_attribute
		                WHERE attname IN ('blockchain_id', 'chain_asset_id') AND NOT attisdropped)
		SELECT DISTINCT child.relname FROM pg_constraint AS con JOIN pg_class AS child ON child.oid = con.conrelid
		 WHERE con.contype = 'f' AND child.relnamespace = 'public'::regnamespace
		   AND con.confrelid IN (SELECT attrelid FROM named) AND con.conrelid NOT IN (SELECT attrelid FROM named)`).
		Scan(&keyed).Error; err != nil || len(keyed) == 0 {
		t.Fatalf("premise: tables that name a network only by a key: %v (%v)", keyed, err)
	}
	for _, table := range slices.Concat(keyed, slices.Collect(maps.Keys(startOverKeeps))) {
		if held[table] == 0 && table != "retired_payout_references" && table != "chain_signer_binding_revisions" {
			t.Errorf("premise: the network holds no row of %s: seed one in seedStartOverNetwork", table)
		}
	}

	triggers := userTriggers(t, db)
	f := rebindFixture{db: db, network: gone.id, asset: gone.asset}
	started, err := f.rebind(t, startOverName, f.consoleRow(t, rebindConsoleAction, gone.id, startOverName,
		rebindReason, 0), f.halt())
	if err != nil {
		t.Fatal(err)
	}

	after := everyRow(t, db)
	if lost := rowsBeside(before, after); len(lost) != 0 {
		t.Errorf("another network's rows are gone or changed: %v", lost)
	}
	left := rowsBeside(after, before)
	if !maps.Equal(left, startOverKeeps) {
		t.Errorf("the start-over leaves of the network\n%v, want\n%v", left, startOverKeeps)
	}
	var treasury string
	if err := db.Raw(`SELECT derivation_index || ' ' || address FROM wallets WHERE meta_id = ?`, gone.meta).
		Scan(&treasury).Error; err != nil || treasury != "0 "+reboundTreasury {
		t.Errorf("the wallet left is %q (%v), want the treasury at index 0", treasury, err)
	}

	// The door names every row that went, but two kinds: the re-bind takes the treasury's readings, and a pending
	// payment's verdicts go with the payment.
	removed := map[string]int64{}
	for table, count := range held {
		if count > left[table] && table != "treasury_custody" && table != "pending_own_spend_verdicts" {
			removed[table] = count - left[table]
		}
	}
	if !maps.Equal(removed, started.Removed) {
		t.Errorf("the door says it removed\n%v, want\n%v", started.Removed, removed)
	}
	if after := userTriggers(t, db); !slices.Equal(triggers, after) {
		t.Errorf("the guards are not as they were:\nbefore %v\nafter  %v", triggers, after)
	}

	// A merchant's retry of a removed payout is refused, never queued; the other network's payout stays.
	for network, reference := range map[uuid.UUID]string{gone.id: gone.payoutReference, kept.id: kept.payoutReference} {
		err := db.Exec(`
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type,
				destination_address, fee_policy, status, requested_by, external_id
			) SELECT gen_random_uuid(), ?, id, 1.5, 'address', 'TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio',
			         'normal', 'queued', 'start-over-test', ? FROM chain_assets WHERE blockchain_id = ? LIMIT 1`,
			network, reference, network).Error
		testutil.RequireRefusal(t, err, "23505", "uq_withdrawals_external_id", "a retried payout reference")
	}
}

// A table added later that names the network's rows by a key alone stops the start-over, which removes nothing: it goes
// in purge_network_data's list.
func TestATableNobodyListedRefusesTheStartOver(t *testing.T) {
	db := testutilDB(t)
	n := seedStartOverNetwork(t, db)
	testutil.MustExec(t, db, `CREATE TABLE public.added_later (block_id uuid PRIMARY KEY REFERENCES public.chain_blocks (id))`)
	testutil.MustExec(t, db, `INSERT INTO added_later SELECT id FROM chain_blocks WHERE blockchain_id = ? AND position = 4`,
		n.id)
	before, triggers := everyRow(t, db), userTriggers(t, db)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err := runtime.Exec(`SELECT public.purge_network_data(?, true)`, n.id).Error
		testutil.RequireRefusal(t, err, "55000", "start_over_rows_still_referenced", "a start-over past an unlisted table")
	})
	if after := everyRow(t, db); !maps.Equal(before, after) {
		t.Errorf("a refused start-over took %v and left %v", rowsBeside(before, after), rowsBeside(after, before))
	}
	if after := userTriggers(t, db); !slices.Equal(triggers, after) {
		t.Errorf("a refused start-over left the guards as %v, want %v", after, triggers)
	}
}

// Nobody judges a payment again when the treasury's address changes, because none is left: the start-over removes them
// before it re-binds, in one transaction.
func TestNoPaymentOfTheNetworkIsLeftWhenItsTreasuryIsRebound(t *testing.T) {
	f := newRebindFixture(t)
	seedDetectedPayment(t, f.db, f.network, strings.Repeat("ab", 32))
	testutil.MustExec(t, f.db, `CREATE TABLE public.payments_at_the_rebind (held bigint)`)
	testutil.MustExec(t, f.db, `
		CREATE FUNCTION public.count_payments_at_the_rebind() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER AS $$
		BEGIN
			INSERT INTO public.payments_at_the_rebind
			SELECT count(*) FROM public.chain_transactions WHERE blockchain_id = NEW.blockchain_id;
			RETURN NEW;
		END $$`)
	testutil.MustExec(t, f.db, `CREATE TRIGGER count_payments BEFORE UPDATE ON public.chain_signer_bindings
		FOR EACH ROW EXECUTE FUNCTION public.count_payments_at_the_rebind()`)
	started, err := f.rebind(t, startOverName, f.consoleRow(t, rebindConsoleAction, f.network, startOverName,
		rebindReason, 0), f.halt())
	if err != nil || started.Removed["chain_transactions"] != 1 {
		t.Fatalf("started over = %+v, %v; want its one payment removed", started, err)
	}
	var held []int64
	if err := f.db.Raw(`SELECT held FROM payments_at_the_rebind`).Scan(&held).Error; err != nil ||
		!slices.Equal(held, []int64{0}) {
		t.Fatalf("payments held at the re-bind: %v (%v), want one re-bind that finds none", held, err)
	}
}

// A payout or a Bitcoin sweep still being written beside the start-over is waited for and then refuses it: without the
// table locks before the check, the start-over would remove a payout the merchant was told is accepted.
func TestTheStartOverWaitsForAPayoutOrSweepWrittenBesideIt(t *testing.T) {
	for table, insert := range map[string]string{
		"withdrawals": `
			INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
				fee_policy, status, requested_by, external_id)
			VALUES (gen_random_uuid(), ?, ?, 1.5, 'address', 'TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio', 'normal', 'queued',
			        'start-over-test', 'beside-the-start-over')`,
		"bitcoin_sweep_runs": `
			INSERT INTO bitcoin_sweep_runs (id, blockchain_id, chain_asset_id, treasury_address, next_attempt_at, created_by)
			VALUES (gen_random_uuid(), ?, ?, 'treasury', now(), 'start-over-test')`,
	} {
		t.Run(table, func(t *testing.T) {
			db := testutilDB(t)
			network, asset := seedTronNetwork(t, db)
			writer := db.Begin()
			defer writer.Rollback()
			testutil.MustExec(t, writer, insert, network, asset)
			done := make(chan error, 1)
			go func() { done <- db.Exec(`SELECT public.purge_network_data(?, true)`, network).Error }()
			testutil.WaitForLockWait(t, db, "purge_network_data")
			if err := writer.Commit().Error; err != nil {
				t.Fatal(err)
			}
			testutil.RequireRefusal(t, <-done, "55000", "start_over_refused_payout_in_flight", "a start-over beside "+table)
			var held int64
			if err := db.Raw(fmt.Sprintf(`SELECT count(*) FROM %s WHERE blockchain_id = ?`, table), network).
				Row().Scan(&held); err != nil || held != 1 {
				t.Fatalf("%s holds %d rows of the network (%v), want the one written", table, held, err)
			}
		})
	}
}
