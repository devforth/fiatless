package treasurycustody

import (
	"strings"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// Payouts the evaluation has to look at, out of settledPayouts settled ones at or below the reading.
const settledPayouts = 20000

// The evaluation of a reading on a network with 20,000 settled payouts, on statistics from before them, on none and on
// fresh ones, reads only the one payout still waiting: what it read of the payouts, their intents, transactions and
// postings stays a handful of rows. Before migration 143 it read every intent of the network and probed each one's
// transaction and postings (R28-SCALE-CUSTODY-HISTORY).
func TestTheEvaluationReadsOnlyTheLandingsStillWaiting(t *testing.T) {
	testutil.Budget(t)
	n := seedTotalsNetwork(t, "tron", "TLandingsScaleTreasury00000000001",
		[]string{"TLandingsScaleDeposit000000000001"}, "TLandingsScaleStranger0000000001", 1450)
	db := n.db
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (id, blockchain_id, stream, next_position, allowlist_revision)
		VALUES (gen_random_uuid(), ?, 'live:tron:canonical:v1', 41, 1)`, n.network)
	waiting, hash := n.signPayout(t, db, n.native)
	n.land(t, db, hash, 30)
	testutil.MustExec(t, db, `ANALYZE`)
	tables := []string{"withdrawals", "signed_transaction_intents", "chain_transactions", "project_asset_postings"}
	// The waiting list's statistics stay those of one landing.
	for _, table := range append(tables, "unsettled_payout_landings") {
		testutil.MustExec(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	seeded := time.Now()
	testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount, destination_type,
				destination_address, fee_policy, status, next_attempt_at, tx_hash, broadcast_at, requested_by)
			SELECT md5('landings-scale-w' || i)::uuid, ?, ?, 1, 'treasury', 1, '1', 'address',
			       'TTotalsPayoutDestination0000000001', 'normal', 'broadcast', NULL, 'c' || lpad(to_hex(i), 63, '0'), now(),
			       'landings-scale'
			  FROM generate_series(1, ?) AS i`, n.network, n.native, settledPayouts)
	})
	testutil.WithTriggersDisabled(t, db, "signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (
				id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token, protocol,
				protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256, serializer,
				signer_key_reference, signer_key_version, signed_by, signed_at)
			SELECT md5('landings-scale-i' || i)::uuid, md5('landings-scale-w' || i)::uuid, ?, ?, 1, 1, 'tron', '{}',
			       'c' || lpad(to_hex(i), 63, '0'), '\x01', decode('c' || lpad(to_hex(i), 63, '0'), 'hex'), 'test', 'key', 'v1',
			       'landings-scale', now()
			  FROM generate_series(1, ?) AS i`, n.network, n.native, settledPayouts)
	})
	// Landed in one statement, then settled in one: each landing waits until its posting takes it off the list.
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position, confirmed_at,
			confirmation_calculated_at, scanner_stale)
		SELECT md5('landings-scale-t' || i)::uuid, ?, 'c' || lpad(to_hex(i), 63, '0'), ?, 20, ?, 'confirmed', true, ?, ?,
		       'count', 1, 1, 0, 100, 20, now(), now(), false
		  FROM generate_series(1, ?) AS i`,
		n.network, n.blocks[20], n.hash(20), n.policyID, n.policyVersion, settledPayouts)
	var listed int
	if err := db.Raw(`SELECT count(*) FROM unsettled_payout_landings WHERE blockchain_id = ?`, n.network).
		Row().Scan(&listed); err != nil {
		t.Fatal(err)
	}
	if listed != settledPayouts+1 {
		t.Fatalf("%d landings wait before their postings, want %d", listed, settledPayouts+1)
	}
	settling := time.Now()
	testutil.MustExec(t, db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role, source_type,
			withdrawal_id, created_by, effective_at)
		SELECT gen_random_uuid(), ?, ?, ?, 'debit', 1, '1', 'principal', 'withdrawal_settlement',
		       md5('landings-scale-w' || i)::uuid, 'landings-scale', now()
		  FROM generate_series(1, ?) AS i`, n.account, n.network, n.native, settledPayouts)
	// Joined to the postings, the settlement scanned them all once per landing waiting: 20,000 by 20,000.
	if took := time.Since(settling); took > 20*time.Second {
		t.Fatalf("%d settlements took %s to take their landings off the list", settledPayouts, took)
	}
	t.Logf("%d payouts landed and settled in %s", settledPayouts, time.Since(seeded).Round(time.Millisecond))

	for _, state := range []struct{ label, sql string }{
		{"statistics from before the payouts", ""},
		{"no statistics", `SELECT count(pg_clear_relation_stats('public', relname::text)) FROM pg_class
		                    WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'i')`},
		{"fresh statistics", `ANALYZE`},
	} {
		if state.sql != "" {
			testutil.MustExec(t, db, state.sql)
		}
		var reason string
		var read int64
		started := time.Now()
		if err := db.Transaction(func(tx *gorm.DB) error {
			testutil.MustExec(t, tx, `SET LOCAL statement_timeout = '20s'`)
			// What this session has read of the payouts' tables, its earlier statements' reads included.
			reads := func() (read int64) {
				if err := tx.Raw(`
					SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) FROM pg_stat_xact_user_tables
					 WHERE relname = ANY (?)`, "{"+strings.Join(tables, ",")+"}").Row().Scan(&read); err != nil {
					t.Fatal(err)
				}
				return read
			}
			before := reads()
			evaluation, err := Evaluate(tx, quietPaths, n.network, n.native, 40, "")
			reason, read = evaluation.Reason, reads()-before
			return err
		}); err != nil {
			t.Fatalf("%s: evaluate: %v", state.label, err)
		}
		t.Logf("%s: the evaluation took %s, reading %d rows of the payouts' tables", state.label,
			time.Since(started).Round(time.Millisecond), read)
		if reason != ReasonPayoutUnsettled {
			t.Fatalf("%s: reason %q, want %q for payout %s", state.label, reason, ReasonPayoutUnsettled, waiting)
		}
		if read > 20 {
			t.Fatalf("%s: the evaluation read %d rows of the payouts' tables for the one payout waiting, beside %d "+
				"settled", state.label, read, settledPayouts)
		}
	}
}

// 2,000 payouts land, then 2,000 more are signed after their transactions landed, each in one statement, on statistics
// from when the tables held a payout or two (autovacuum off): each landing finds its intent, and each intent its
// landing, by hash (migration 143). ANDed with the network, statistics like these took an index that leads with the
// network and read every one of its rows once per row (100,000 intents beside 100,000 transactions ran for 14 minutes).
func TestALandingAndItsIntentFindEachOtherByHashOnStaleStatistics(t *testing.T) {
	n := seedTotalsNetwork(t, "tron", "TLandingsProbeTreasury00000000001",
		[]string{"TLandingsProbeDeposit000000000001"}, "TLandingsProbeStranger0000000001", 1454)
	db := n.db
	_, hash := n.signPayout(t, db, n.native)
	n.land(t, db, hash, 30)
	testutil.MustExec(t, db, `ANALYZE`)
	for _, table := range []string{"withdrawals", "signed_transaction_intents", "chain_transactions"} {
		testutil.MustExec(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	const payouts = 2000
	withdraw := func(from, to int) {
		testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `
				INSERT INTO withdrawals (
					id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount, destination_type,
					destination_address, fee_policy, status, next_attempt_at, tx_hash, broadcast_at, requested_by)
				SELECT md5('landings-probe-w' || i)::uuid, ?, ?, 1, 'treasury', 1, '1', 'address',
				       'TTotalsPayoutDestination0000000001', 'normal', 'broadcast', NULL, 'd' || lpad(to_hex(i), 63, '0'),
				       now(), 'landings-probe'
				  FROM generate_series(?::int, ?::int) AS i`, n.network, n.native, from, to)
		})
	}
	// The intents' guard checks a payout's lease; these are the ledger's shapes without the lane that signs them.
	sign := func(tx *gorm.DB, from, to int) {
		testutil.MustExec(t, tx, `ALTER TABLE signed_transaction_intents DISABLE TRIGGER signed_transaction_intents_insert_guard`)
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (
				id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token,
				protocol, protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256, serializer,
				signer_key_reference, signer_key_version, signed_by, signed_at)
			SELECT md5('landings-probe-i' || i)::uuid, md5('landings-probe-w' || i)::uuid, ?, ?, 1, 1, 'tron', '{}',
			       'd' || lpad(to_hex(i), 63, '0'), '\x01', decode('d' || lpad(to_hex(i), 63, '0'), 'hex'), 'test', 'key',
			       'v1', 'landings-probe', now()
			  FROM generate_series(?::int, ?::int) AS i`, n.network, n.native, from, to)
		testutil.MustExec(t, tx, `ALTER TABLE signed_transaction_intents ENABLE TRIGGER signed_transaction_intents_insert_guard`)
	}
	land := func(tx *gorm.DB, from, to int) {
		testutil.MustExec(t, tx, `
			INSERT INTO chain_transactions (
				id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
				effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
				current_confirmation_count, remaining_confirmation_count, progress_percent, required_position,
				confirmed_at, confirmation_calculated_at, scanner_stale)
			SELECT md5('landings-probe-t' || i)::uuid, ?, 'd' || lpad(to_hex(i), 63, '0'), ?, 20, ?, 'confirmed', true,
			       ?, ?, 'count', 1, 1, 0, 100, 20, now(), now(), false
			  FROM generate_series(?::int, ?::int) AS i`,
			n.network, n.blocks[20], n.hash(20), n.policyID, n.policyVersion, from, to)
	}
	// What one write, its triggers included, read of a table, counted in the write's own transaction.
	reads := func(step, table string, limit int64, write func(tx *gorm.DB)) {
		var read int64
		if err := db.Transaction(func(tx *gorm.DB) error {
			count := func() (read int64) {
				if err := tx.Raw(`
					SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) FROM pg_stat_xact_user_tables
					 WHERE relname = ?`, table).Row().Scan(&read); err != nil {
					t.Fatal(err)
				}
				return read
			}
			before := count()
			write(tx)
			read = count() - before
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s read %d rows of %s", step, read, table)
		if read > limit {
			t.Fatalf("%s read %d rows of %s, past %d: each row read the network's", step, read, table, limit)
		}
	}
	// The network's signed payouts that never landed: past about 10,000 the (network, hash) index is a level taller
	// than the (network, signed bytes) one, and statistics of one intent priced a probe by both keys through the latter.
	withdraw(10*payouts+1, 20*payouts)
	if err := db.Transaction(func(tx *gorm.DB) error { sign(tx, 10*payouts+1, 20*payouts); return nil }); err != nil {
		t.Fatal(err)
	}
	reads("a block of 300 transactions none of ours", "signed_transaction_intents", 2*300, func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO chain_transactions (
				id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
				effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
				current_confirmation_count, remaining_confirmation_count, progress_percent, required_position,
				confirmed_at, confirmation_calculated_at, scanner_stale)
			SELECT md5('landings-probe-foreign' || i)::uuid, ?, 'e' || lpad(to_hex(i), 63, '0'), ?, 20, ?, 'confirmed',
			       true, ?, ?, 'count', 1, 1, 0, 100, 20, now(), now(), false
			  FROM generate_series(1, 300) AS i`,
			n.network, n.blocks[20], n.hash(20), n.policyID, n.policyVersion)
	})
	withdraw(1, payouts)
	if err := db.Transaction(func(tx *gorm.DB) error { sign(tx, 1, payouts); return nil }); err != nil {
		t.Fatal(err)
	}
	reads("2,000 landings of signed payouts", "signed_transaction_intents", 10*payouts,
		func(tx *gorm.DB) { land(tx, 1, payouts) })
	withdraw(payouts+1, 2*payouts)
	if err := db.Transaction(func(tx *gorm.DB) error { land(tx, payouts+1, 2*payouts); return nil }); err != nil {
		t.Fatal(err)
	}
	reads("2,000 payouts signed after they landed", "chain_transactions", 10*payouts, func(tx *gorm.DB) {
		sign(tx, payouts+1, 2*payouts)
	})
	var waiting int64
	if err := db.Raw(`SELECT count(*) FROM unsettled_payout_landings WHERE blockchain_id = ?`, n.network).
		Row().Scan(&waiting); err != nil {
		t.Fatal(err)
	}
	if waiting != 2*payouts+1 {
		t.Fatalf("%d landings wait, want %d", waiting, 2*payouts+1)
	}
}

// M29-MG3: on statistics taken while the intents held one row, a probe by network and hash is priced through whichever
// index on the network is shortest. With 64-character hashes, between about 10,000 and 13,000 intents (and again from
// about 600,000) the (network, signed bytes) index is a level shorter than both the hash index and (network, hash), so
// that probe reads the network's every intent per landing; at 22,000 all three are the same height and it hides. This
// size sits inside the window, and checks first that the tie is real there, so a change of key sizes that moves the
// window fails it loudly.
func TestALandingInsideTheIndexTieWindowFindsItsIntentByHash(t *testing.T) {
	n := seedTotalsNetwork(t, "tron", "TLandingsProbeTreasury00000000001",
		[]string{"TLandingsProbeDeposit000000000001"}, "TLandingsProbeStranger0000000001", 1454)
	db := n.db
	_, hash := n.signPayout(t, db, n.native)
	n.land(t, db, hash, 30)
	testutil.MustExec(t, db, `ANALYZE`)
	for _, table := range []string{"withdrawals", "signed_transaction_intents", "chain_transactions"} {
		testutil.MustExec(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	// 9,999 payouts that never land and 1,000 that do: 11,000 intents with the first, inside the window.
	const never, payouts = 9999, 1000
	withdraw := func(from, to int) {
		testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `
				INSERT INTO withdrawals (
					id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount, destination_type,
					destination_address, fee_policy, status, next_attempt_at, tx_hash, broadcast_at, requested_by)
				SELECT md5('landings-probe-w' || i)::uuid, ?, ?, 1, 'treasury', 1, '1', 'address',
				       'TTotalsPayoutDestination0000000001', 'normal', 'broadcast', NULL, 'd' || lpad(to_hex(i), 63, '0'),
				       now(), 'landings-probe'
				  FROM generate_series(?::int, ?::int) AS i`, n.network, n.native, from, to)
		})
	}
	sign := func(tx *gorm.DB, from, to int) {
		testutil.MustExec(t, tx, `ALTER TABLE signed_transaction_intents DISABLE TRIGGER signed_transaction_intents_insert_guard`)
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (
				id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token,
				protocol, protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256, serializer,
				signer_key_reference, signer_key_version, signed_by, signed_at)
			SELECT md5('landings-probe-i' || i)::uuid, md5('landings-probe-w' || i)::uuid, ?, ?, 1, 1, 'tron', '{}',
			       'd' || lpad(to_hex(i), 63, '0'), '\x01', decode('d' || lpad(to_hex(i), 63, '0'), 'hex'), 'test', 'key',
			       'v1', 'landings-probe', now()
			  FROM generate_series(?::int, ?::int) AS i`, n.network, n.native, from, to)
		testutil.MustExec(t, tx, `ALTER TABLE signed_transaction_intents ENABLE TRIGGER signed_transaction_intents_insert_guard`)
	}
	withdraw(100001, 100000+never)
	withdraw(1, payouts)
	if err := db.Transaction(func(tx *gorm.DB) error {
		sign(tx, 100001, 100000+never)
		sign(tx, 1, payouts)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// What a statement read of a table, its triggers included, counted in its own transaction.
	reads := func(table string, write func(tx *gorm.DB)) (read int64) {
		if err := db.Transaction(func(tx *gorm.DB) error {
			count := func() (read int64) {
				if err := tx.Raw(`
					SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) FROM pg_stat_xact_user_tables
					 WHERE relname = ?`, table).Row().Scan(&read); err != nil {
					t.Fatal(err)
				}
				return read
			}
			before := count()
			write(tx)
			read = count() - before
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return read
	}
	// The premise: the probe the mutant writes, under the function's settings, reads the network's intents here.
	premise := reads("signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `SET LOCAL enable_seqscan = off`)
		testutil.MustExec(t, tx, `SET LOCAL jit = off`)
		var found int64
		if err := tx.Raw(`
			SELECT count(*)
			  FROM (SELECT ?::uuid AS blockchain_id, 'd' || lpad(to_hex(i), 63, '0') AS tx_hash
			          FROM generate_series(1, 10) AS i) AS landed
			 CROSS JOIN LATERAL (
			       SELECT intent.id FROM public.signed_transaction_intents AS intent
			        WHERE intent.blockchain_id = landed.blockchain_id AND intent.tx_hash = landed.tx_hash
			       OFFSET 0) AS intent`, n.network).Row().Scan(&found); err != nil {
			t.Fatal(err)
		}
		if found != 10 {
			t.Fatalf("premise: the probe found %d of 10 intents", found)
		}
	})
	t.Logf("the (network, hash) probe read %d intent rows for 10 landings at %d intents", premise, never+payouts+1)
	if premise < 10*never {
		t.Fatalf("premise: at %d intents the (network, hash) probe read %d rows for 10 landings, so this size no longer "+
			"ties the indexes; pick a size where (network, signed bytes) is a level shorter than the hash index",
			never+payouts+1, premise)
	}
	read := reads("signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO chain_transactions (
				id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
				effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
				current_confirmation_count, remaining_confirmation_count, progress_percent, required_position,
				confirmed_at, confirmation_calculated_at, scanner_stale)
			SELECT md5('landings-probe-t' || i)::uuid, ?, 'd' || lpad(to_hex(i), 63, '0'), ?, 20, ?, 'confirmed', true,
			       ?, ?, 'count', 1, 1, 0, 100, 20, now(), now(), false
			  FROM generate_series(1, ?::int) AS i`,
			n.network, n.blocks[20], n.hash(20), n.policyID, n.policyVersion, payouts)
	})
	t.Logf("%d landings of signed payouts read %d rows of signed_transaction_intents", payouts, read)
	if read > 10*payouts {
		t.Fatalf("%d landings read %d intent rows, past %d: each landing read the network's intents", payouts, read,
			10*payouts)
	}
	var waiting int64
	if err := db.Raw(`SELECT count(*) FROM unsettled_payout_landings WHERE blockchain_id = ?`, n.network).
		Row().Scan(&waiting); err != nil {
		t.Fatal(err)
	}
	if waiting != payouts+1 {
		t.Fatalf("%d landings wait, want %d", waiting, payouts+1)
	}
}
