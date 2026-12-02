package ops

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// What starting a network over keeps: the network itself. Every other table keyed to it is data and goes.
var startOverConfiguration = []string{
	"asset_allowlist_revisions", "chain_asset_states", "chain_assets", "chain_runtime_identities",
	"chain_signer_binding_revisions", "chain_signer_bindings", "chain_sweep_declines", "chain_sweep_policies",
	"chain_sweep_switches", "confirmation_policies", "confirmation_policy_heads", "evm_fee_policies",
	"retired_payout_references", "treasury_custody", "wallet_meta", "xrpl_supported_issuers",
}

type startOverNetwork struct {
	id, asset, meta, deposit uuid.UUID
	payoutReference          string
}

// A Tron network with a row in most of what a running network writes: its root and wallets, a customer address and
// the deposit credited to it, the ledger's account and posting, a failed payout, a history walk, the treasury's
// reading and an idempotency key.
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
	exec(`INSERT INTO wallet_meta (id, main_wallet, blockchain_id, last_index) VALUES (?, ?, ?, 1)`, n.meta, tronTreasury, id)
	exec(`
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44''/195''/0''/0/0', now(), now()), (?, ?, ?, 1, 'm/44''/195''/0''/0/1', now(), now())`,
		main, tronTreasury, n.meta, n.deposit, customer, n.meta)
	exec(`
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address, status,
			next_attempt_at, completed_at, requested_by, history_sync_status, history_sync_completed_at
		) VALUES (?, ?, ?, 'customer-1', 'default', 'default', ?, 'active', NULL, now(), 'start over test', 'completed',
		          now())`, n.deposit, id, n.deposit, customer)
	exec(`
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision,
			created_at)
		SELECT ?, blockchain_id, chain_asset_id, allowlist_revision, clock_timestamp() FROM chain_asset_states
		 WHERE chain_asset_id = ?`, n.deposit, asset)
	hash := func(position int) string { return fmt.Sprintf("%s%056d", suffix, position) }
	for position := 4; position <= 5; position++ {
		exec(`
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
			VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized')`, uuid.New(), id, position, hash(position),
			hash(position-1))
	}
	transaction, event := uuid.New(), uuid.New()
	exec(`
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position, confirmed_at,
			confirmation_calculated_at, scanner_stale, scanner_lag, created_at, updated_at
		) SELECT ?, block.blockchain_id, ?, block.id, block.position, block.block_hash, 'confirmed', true,
		         head.policy_id, policy.version, 'count', 1, 1, 0, 100, block.position, now(), now(), false, 0, now(), now()
		    FROM chain_blocks AS block
		    JOIN confirmation_policy_heads AS head ON head.blockchain_id = block.blockchain_id
		    JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		   WHERE block.blockchain_id = ? AND block.position = 4`, transaction, hash(40), id)
	exec(`
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind,
			source, status, finality, allowlist_revision, event_time
		) SELECT ?, blockchain_id, id, position, block_hash, ?, 'start-over:' || ?, ?, 'transfer', 'node', 'canonical',
		         'confirmed', 1, now()
		    FROM chain_blocks WHERE blockchain_id = ? AND position = 4`, event, transaction, hash(40), hash(40), id)
	exec(`
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, 'to', 0, ?, ?, 5, '5', 'balance_delta')`, uuid.New(), id, event, asset, customer)
	// Keyed to the network by its asset alone.
	exec(`INSERT INTO own_spend_verdicts (chain_transaction_id, chain_asset_id, sent_by_own_wallet) VALUES (?, ?, false)`,
		transaction, asset)
	account, audit := uuid.New(), uuid.New()
	exec(`INSERT INTO project_asset_accounts (id, blockchain_id, chain_asset_id, status, metadata)
		VALUES (?, ?, ?, 'active', '{}'::jsonb)`, account, id, asset)
	exec(`
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'system', 'start-over-test', 'balance.seed', 'project_asset_account', ?, '{}'::jsonb, now())`,
		audit, account.String())
	exec(`
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
			source_type, audit_event_id, created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, 'credit', 100, '100', 'adjustment', 'operator_adjustment', ?, 'start-over-test',
		          now(), now())`, uuid.New(), account, id, asset, audit)
	exec(`
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, amount, raw_amount, destination_type,
			destination_address, fee_policy, status, requested_by, external_id, completed_at, next_attempt_at, failure_code,
			failure_message, failure_retryable
		) VALUES (?, ?, ?, 1, 1.5, '1.5', 'address', 'TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio', 'normal', 'failed',
		          'start-over-test', ?, now(), NULL, 'test_failed', 'failed for the test', false)`,
		uuid.New(), id, asset, n.payoutReference)
	exec(`
		INSERT INTO treasury_custody (blockchain_id, chain_asset_id, position, source, treasury_balance)
		VALUES (?, ?, 7, 'node', 100)`, id, asset)
	exec(`
		INSERT INTO deposit_balance_readings (deposit_wallet_id, chain_asset_id, blockchain_id, from_position, to_position,
			block_hash, balance, read_at)
		VALUES (?, ?, ?, 5, 5, ?, 5, now())`, n.deposit, asset, id, hash(5))
	// A job and its asset snapshot land together.
	job := uuid.New()
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO history_backfill_jobs (
				id, wallet_id, blockchain_id, deposit_wallet_id, provider, stream, generation, frozen_upper_boundary,
				boundary_captured_at, opaque_cursor, allowlist_revision, status, attempt_count, delivery_count,
				max_attempts, created_at, updated_at
			) VALUES (?, ?, ?, NULL, 'tronscan', 'tron_transactions', 1, '{"position": 1}'::jsonb, now(), '{}'::jsonb, 1,
			          'pending', 0, 0, 4, now(), now())`, job, main, id).Error; err != nil {
			return err
		}
		return tx.Exec(`
			INSERT INTO history_backfill_job_assets (history_backfill_job_id, deposit_wallet_id, blockchain_id,
				chain_asset_id, allowlist_revision)
			VALUES (?, NULL, ?, ?, 1)`, job, id, asset).Error
	}); err != nil {
		t.Fatalf("seed the treasury's walk: %v", err)
	}
	exec(`
		INSERT INTO idempotency_keys (id, idempotency_key, operation, request_hash, status, resource_type, resource_id,
			response_status, response_headers, response_body, completed_at, expires_at, created_at, updated_at)
		VALUES (?, ?, 'create_wallet', sha256('start over'::bytea), 'completed', 'deposit_wallet', ?, 201, '{}'::jsonb, '{}'::jsonb,
		        now(), now() + interval '1 day', now(), now())`, uuid.New(), "key-"+suffix, n.deposit)
	return n
}

// The network's tables as the database finds them, each with the predicate on the network.
func networkDataRelations(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	var rows []struct{ Relation, Predicate string }
	if err := db.Raw(`SELECT relation, predicate FROM public.network_data_relations()`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	relations := map[string]string{}
	for _, row := range rows {
		relations[row.Relation] = row.Predicate
	}
	return relations
}

func networkRows(t *testing.T, db *gorm.DB, relations map[string]string, network uuid.UUID) map[string]int64 {
	t.Helper()
	counts := map[string]int64{}
	for relation, predicate := range relations {
		var held int64
		args := make([]any, strings.Count(predicate, "$1"))
		for i := range args {
			args[i] = network
		}
		if err := db.Raw(fmt.Sprintf(`SELECT count(*) FROM public.%q WHERE %s`, relation,
			strings.ReplaceAll(predicate, "$1", "?::uuid")), args...).Row().Scan(&held); err != nil {
			t.Fatalf("count %s: %v", relation, err)
		}
		counts[relation] = held
	}
	for _, kept := range []string{"treasury_custody", "chain_signer_bindings", "retired_payout_references", "wallet_meta"} {
		var held int64
		if err := db.Raw(fmt.Sprintf(`SELECT count(*) FROM public.%q WHERE blockchain_id = ?`, kept), network).
			Row().Scan(&held); err != nil {
			t.Fatal(err)
		}
		counts[kept] = held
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

// The proof on a built database: every row of the network goes, as the catalog finds them, and no other network
// loses one; a removed payout's reference stays taken and every guard is back on.
func TestStartingOverRemovesEveryRowOfTheNetworkAndNoOtherNetworksRow(t *testing.T) {
	db := testutilDB(t)
	gone, kept := seedStartOverNetwork(t, db), seedStartOverNetwork(t, db)
	relations := networkDataRelations(t, db)

	// Every table keyed to a network is data unless it is the network's configuration.
	var keyed []string
	if err := db.Raw(`
		SELECT DISTINCT c.relname FROM pg_class AS c
		  JOIN pg_namespace AS n ON n.oid = c.relnamespace AND n.nspname = 'public'
		  JOIN pg_attribute AS a ON a.attrelid = c.oid AND a.attname IN ('blockchain_id', 'chain_asset_id')
		 WHERE c.relkind = 'r' AND NOT a.attisdropped ORDER BY 1`).Scan(&keyed).Error; err != nil {
		t.Fatal(err)
	}
	for _, table := range keyed {
		if _, data := relations[table]; data == slices.Contains(startOverConfiguration, table) {
			t.Errorf("%s is data: %v, configuration: %v; it must be exactly one", table, data,
				slices.Contains(startOverConfiguration, table))
		}
	}

	triggers := userTriggers(t, db)
	keptBefore, goneBefore := networkRows(t, db, relations, kept.id), networkRows(t, db, relations, gone.id)
	var held []string
	for relation, count := range goneBefore {
		if count > 0 && relations[relation] != "" {
			held = append(held, relation)
		}
	}
	if len(held) < 20 {
		t.Fatalf("premise: the network holds rows in only %d tables: %v", len(held), held)
	}

	f := rebindFixture{db: db, network: gone.id, asset: gone.asset}
	started, err := f.rebind(t, startOverName, f.consoleRow(t, rebindConsoleAction, gone.id, startOverName,
		rebindReason, 0), f.halt())
	if err != nil {
		t.Fatal(err)
	}

	goneAfter := networkRows(t, db, relations, gone.id)
	for relation := range relations {
		if goneAfter[relation] != 0 {
			t.Errorf("%s still holds %d rows of the network", relation, goneAfter[relation])
		}
		if goneBefore[relation] != started.Removed[relation] {
			t.Errorf("%s held %d rows, the door says it removed %d", relation, goneBefore[relation],
				started.Removed[relation])
		}
	}
	if goneAfter["treasury_custody"] != 0 || goneAfter["chain_signer_bindings"] != 1 ||
		goneAfter["retired_payout_references"] != 1 || goneAfter["wallet_meta"] != 1 {
		t.Errorf("the network keeps %v", goneAfter)
	}
	if keptAfter := networkRows(t, db, relations, kept.id); !maps.Equal(keptBefore, keptAfter) {
		t.Errorf("another network lost rows:\nbefore %v\nafter  %v", keptBefore, keptAfter)
	}
	if after := userTriggers(t, db); !slices.Equal(triggers, after) {
		t.Errorf("the guards are not as they were:\nbefore %v\nafter  %v", triggers, after)
	}

	// A merchant's retry of a removed payout is refused, never queued; the other network's payout stays.
	for network, reference := range map[uuid.UUID]string{gone.id: gone.payoutReference, kept.id: kept.payoutReference} {
		err := db.Exec(`
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, allowlist_revision, amount, raw_amount, destination_type,
				destination_address, fee_policy, status, requested_by, external_id
			) SELECT gen_random_uuid(), ?, chain_asset_id, 1, 1.5, '1.5', 'address', 'TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio',
			         'normal', 'queued', 'start-over-test', ? FROM chain_asset_states WHERE blockchain_id = ? LIMIT 1`,
			network, reference, network).Error
		testutil.RequireRefusal(t, err, "23505", "uq_withdrawals_external_id", "a retried payout reference")
	}
	// Nothing an idempotency key replays names a removed address.
	var keys []string
	if err := db.Raw(`SELECT idempotency_key FROM idempotency_keys ORDER BY 1`).Scan(&keys).Error; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, []string{"key-" + kept.id.String()[:8]}) {
		t.Fatalf("idempotency keys left %v", keys)
	}
}
