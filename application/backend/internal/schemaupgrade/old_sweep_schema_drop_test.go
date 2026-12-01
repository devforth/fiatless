package schemaupgrade

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const oldSweepSchemaDrop = "184_the_old_sweep_engine_leaves_the_schema"

var evidenceGuard = regexp.MustCompile(`(?s)DO \$evidence\$.*?\$evidence\$;`)

// Version 183 again on db: the old sweep engine's tables, as the upgrade finds them. The rollbacks' evidence guard is
// left out, as a test seeds before it reaches the version it tests; TestTheHeadRollbackRefusesToDestroyEvidenceOnItsOwn
// holds the guard.
func beforeOldSweepSchemaDrop(t *testing.T, db *gorm.DB) {
	t.Helper()
	version, err := strconv.ParseUint(strings.SplitN(oldSweepSchemaDrop, "_", 2)[0], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	downs := testutil.ConcatenatedDownMigrationsFrom(t, version)
	if !evidenceGuard.MatchString(downs) {
		t.Fatal("premise: the rollbacks carry no evidence guard to leave out")
	}
	mustExec(t, db, evidenceGuard.ReplaceAllString(downs, ""))
}

// The drop over what pin left at version 183, all rolled back; check reads the schema the drop left.
func dropOldSweepTablesOver(t *testing.T, pin, check func(*testing.T, *gorm.DB)) error {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	var upgrade error
	err := db.Transaction(func(tx *gorm.DB) error {
		beforeOldSweepSchemaDrop(t, tx)
		pin(t, tx)
		if upgrade = tx.Exec(migrationBody(t, oldSweepSchemaDrop+".up.sql")).Error; upgrade == nil && check != nil {
			check(t, tx)
		}
		return errRolledBack
	})
	if !errors.Is(err, errRolledBack) {
		t.Fatalf("the upgrade's transaction ended %v", err)
	}
	return upgrade
}

// One row in a kept table at values, its triggers off and its checks and keys dropped inside the caller's
// transaction: the drain check reads these columns alone.
func pinKeptRow(t *testing.T, tx *gorm.DB, table string, values map[string]string) {
	t.Helper()
	pinRow(t, tx, table, "cf", values)
}

func quoted(value any) string { return "'" + fmt.Sprint(value) + "'" }

// An old engine transaction that landed and was never linked, or with no old intent a landing of another lane's.
func pinLanding(t *testing.T, tx *gorm.DB, network uuid.UUID, hash string, oldIntent bool) uuid.UUID {
	t.Helper()
	landed := uuid.New()
	pinKeptRow(t, tx, "chain_transactions", map[string]string{
		"id": quoted(landed), "blockchain_id": quoted(network), "tx_hash": quoted(hash), "state": "'confirmed'"})
	if oldIntent {
		pinRow(t, tx, "evm_sweep_signed_transaction_intents", "fcuxp", map[string]string{
			"blockchain_id": quoted(network), "tx_hash": quoted(hash), "evm_sweep_leg_execution_id": "gen_random_uuid()"})
	}
	pinKeptRow(t, tx, "unlinked_sweep_landings", map[string]string{
		"chain_transaction_id": quoted(landed), "blockchain_id": quoted(network)})
	return landed
}

// Migration 182's arms again, then what only the old engine could finish: each refuses by its own name, while a
// Bitcoin consolidation's or an internal move's landing waits on and a drained engine's tables leave.
func TestTheOldSweepTablesLeaveOnlyOnceNothingOfTheirsWaits(t *testing.T) {
	t.Parallel()
	status := func(table, live string) func(*testing.T, *gorm.DB) {
		return func(t *testing.T, tx *gorm.DB) { pinOldSweepRow(t, tx, table, live) }
	}
	for _, arm := range []struct {
		name, named string
		pin         func(*testing.T, *gorm.DB)
	}{
		{"a fee hold", "evm_sweep_fee_reservations: a fee hold is active",
			status("evm_sweep_fee_reservations", "active")},
		{"a leg", "evm_sweep_leg_executions: a leg is not terminal",
			status("evm_sweep_leg_executions", "reconciliation_required")},
		{"a nonce", "evm_sweep_nonce_allocations: a nonce is live", status("evm_sweep_nonce_allocations", "broadcast")},
		{"a reconciliation case", "evm_sweep_reconciliation_cases: a case is unresolved",
			status("evm_sweep_reconciliation_cases", "operator_attention")},
		{"a reorg case", "evm_sweep_canonical_reorg_cases: a case is unresolved",
			status("evm_sweep_canonical_reorg_cases", "reappeared")},
		{"an unlinked landing", "unlinked_sweep_landings: an old engine landing waits for its link",
			func(t *testing.T, tx *gorm.DB) { pinLanding(t, tx, uuid.New(), "0x"+strings.Repeat("a1", 32), true) }},
		{"a frozen account", "project_asset_accounts: an account is frozen for an old engine reorg",
			func(t *testing.T, tx *gorm.DB) {
				pinKeptRow(t, tx, "project_asset_accounts", map[string]string{
					"status": "'frozen'", "status_reason_code": "'evm_sweep_canonical_reorg'"})
			}},
	} {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			err := dropOldSweepTablesOver(t, arm.pin, nil)
			if err == nil || !strings.Contains(err.Error(), "old_sweeps_not_drained: "+arm.named) {
				t.Fatalf("the drop over %s = %v, want old_sweeps_not_drained naming %q", arm.name, err, arm.named)
			}
			// Its own arm alone: the other tables are empty, so a second name would be another arm misfiring.
			if strings.Contains(err.Error(), "; ") {
				t.Fatalf("the refusal names more than its own arm: %v", err)
			}
		})
	}

	t.Run("a Bitcoin and an internal move landing", func(t *testing.T) {
		t.Parallel()
		network := uuid.New()
		var bitcoin, internal uuid.UUID
		err := dropOldSweepTablesOver(t, func(t *testing.T, tx *gorm.DB) {
			// An old engine's intent on the network, for another hash: only the same transaction holds the drop.
			pinRow(t, tx, "evm_sweep_signed_transaction_intents", "fcuxp", map[string]string{
				"blockchain_id": quoted(network), "tx_hash": quoted("0x" + strings.Repeat("b2", 32))})
			bitcoin = pinLanding(t, tx, network, strings.Repeat("c3", 32), false)
			pinKeptRow(t, tx, "bitcoin_sweep_intents", map[string]string{
				"blockchain_id": quoted(network), "txid": quoted(strings.Repeat("c3", 32))})
			internal = pinLanding(t, tx, network, "0x"+strings.Repeat("d4", 32), false)
		}, func(t *testing.T, tx *gorm.DB) {
			var waiting int64
			if err := tx.Raw(`SELECT count(*) FROM unlinked_sweep_landings WHERE chain_transaction_id IN (?, ?)`,
				bitcoin, internal).Scan(&waiting).Error; err != nil || waiting != 2 {
				t.Fatalf("after the drop %d of the two landings wait (%v), want both", waiting, err)
			}
		})
		if err != nil {
			t.Fatalf("a Bitcoin and an internal move landing stopped the drop: %v", err)
		}
	})

	t.Run("a drained engine", func(t *testing.T) {
		t.Parallel()
		err := dropOldSweepTablesOver(t, func(t *testing.T, tx *gorm.DB) {
			for table, ended := range map[string]string{
				"evm_sweep_sessions": "planned", "evm_sweep_items": "queued", "evm_sweep_fee_reservations": "released",
				"evm_sweep_leg_executions": "settled", "evm_sweep_nonce_allocations": "confirmed",
				"evm_sweep_reconciliation_cases": "resolved", "evm_sweep_canonical_reorg_cases": "resolved",
			} {
				pinOldSweepRow(t, tx, table, ended)
			}
			pinKeptRow(t, tx, "project_asset_accounts", map[string]string{
				"status": "'frozen'", "status_reason_code": "'operator_frozen'"})
		}, func(t *testing.T, tx *gorm.DB) {
			var left []string
			if err := tx.Raw(`
				SELECT c.relname FROM pg_class AS c JOIN pg_namespace AS n ON n.oid = c.relnamespace
				 WHERE n.nspname = 'public' AND c.relkind = 'r'
				   AND (c.relname LIKE 'evm\_sweep\_%' OR c.relname IN ('tron_sweep_transaction_intents',
				        'solana_sweep_transaction_intents', 'xrpl_sweep_transaction_intents', 'xrpl_sweep_account_reserves'))`).
				Scan(&left).Error; err != nil || len(left) != 0 {
				t.Fatalf("after the drop the old engine's tables %v remain (%v)", left, err)
			}
		})
		if err != nil {
			t.Fatalf("a drained engine refused the drop: %v", err)
		}
	})
}

// What the drop keeps of the rows it finds: every payout names a reference, a settled one too, while a sweep keeps
// none; the old engine's account-chain nonce cursors and its reconciliation cases' set-aside rows leave, the rest stay.
func TestTheDropGivesEveryPayoutAReferenceAndKeepsOnlyWhatTheNewSchemaHolds(t *testing.T) {
	t.Parallel()
	network, evm, ceremony, payoutCase, reconciliationCase := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	referenced, bare, settled, sweep := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	err := dropOldSweepTablesOver(t, func(t *testing.T, tx *gorm.DB) {
		pinKeptRow(t, tx, "blockchains", map[string]string{"id": quoted(network)})
		// The INSERT audit reads the head's columns: the ones 184 drops are filled by default here.
		mustExec(t, tx, `ALTER TABLE evm_account_nonce_states DISABLE TRIGGER USER,
			ALTER COLUMN observed_pending_nonce SET DEFAULT 0, ALTER COLUMN observed_at SET DEFAULT now()`)
		mustExec(t, tx, `INSERT INTO evm_account_nonce_states (id, blockchain_id, address, next_nonce)
			VALUES (?, ?, '0x52908400098527886e0f7030069857d2e4169ee7', 3), (?, ?, 'TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t', 0)`,
			evm, network, ceremony, network)
		mustExec(t, tx, `ALTER TABLE evm_account_nonce_states ENABLE TRIGGER USER`)
		mustExec(t, tx, `ALTER TABLE lane_item_quarantine ALTER COLUMN status SET DEFAULT 'counting',
			ALTER COLUMN last_failed_at SET DEFAULT now()`)
		mustExec(t, tx, `INSERT INTO lane_item_quarantine (id, lane, item_id, blockchain_id, failure_code,
			consecutive_failures, first_failed_at) VALUES (?, 'payout', gen_random_uuid(), ?, 'x', 1, now()),
			(?, 'sweep_reconciliation', gen_random_uuid(), ?, 'x', 1, now())`,
			payoutCase, network, reconciliationCase, network)
		for id, row := range map[uuid.UUID]map[string]string{
			referenced: {"external_id": "'order-1'"},
			bare:       {},
			settled:    {"status": "'confirmed'"},
			sweep:      {"kind": "'sweep'"},
		} {
			row["id"] = quoted(id)
			pinKeptRow(t, tx, "withdrawals", row)
		}
		// The backfill passes the guards that refuse any change to a payout's reference or to a settled payout.
		mustExec(t, tx, `ALTER TABLE withdrawals ENABLE TRIGGER USER`)
	}, func(t *testing.T, tx *gorm.DB) {
		references := map[uuid.UUID]string{}
		var rows []struct {
			ID        uuid.UUID `gorm:"column:id"`
			Reference *string   `gorm:"column:external_id"`
		}
		if err := tx.Raw(`SELECT id, external_id FROM withdrawals WHERE id IN (?, ?, ?, ?)`, referenced, bare, settled,
			sweep).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			references[row.ID] = "-"
			if row.Reference != nil {
				references[row.ID] = *row.Reference
			}
		}
		for id, want := range map[uuid.UUID]string{
			referenced: "order-1", bare: "legacy:" + bare.String(), settled: "legacy:" + settled.String(), sweep: "-",
		} {
			if references[id] != want {
				t.Errorf("after the drop withdrawal %s names %q, want %q", id, references[id], want)
			}
		}
		var cursors, cases []string
		if err := tx.Raw(`SELECT id::text FROM evm_account_nonce_states WHERE blockchain_id = ?`, network).
			Scan(&cursors).Error; err != nil {
			t.Fatal(err)
		}
		if err := tx.Raw(`SELECT id::text FROM lane_item_quarantine WHERE blockchain_id = ?`, network).
			Scan(&cases).Error; err != nil {
			t.Fatal(err)
		}
		if strings.Join(cursors, ",") != evm.String() || strings.Join(cases, ",") != payoutCase.String() {
			t.Errorf("after the drop the nonce cursors are %v and the set-aside cases %v, want the EVM cursor %s "+
				"and the payout's case %s", cursors, cases, evm, payoutCase)
		}
	})
	if err != nil {
		t.Fatalf("the drop refused: %v", err)
	}
}

// Every payout names the merchant's reference, as the schema enforces it; a sweep and a gas top-up name none.
func TestEveryPayoutCarriesItsReference(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var definition string
	if err := db.Raw(`SELECT pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conrelid = 'public.withdrawals'::regclass AND conname = 'ck_withdrawals_payout_external_id'`).
		Scan(&definition).Error; err != nil || !strings.HasPrefix(definition, "CHECK ") {
		t.Fatalf("ck_withdrawals_payout_external_id = %q, %v; want a CHECK", definition, err)
	}
	for _, row := range []struct {
		kind      string
		reference any
		admitted  bool
	}{
		{"payout", nil, false}, {"payout", "order-1", true}, {"sweep", nil, true}, {"gas_top_up", nil, true},
	} {
		// NULL admits a row, so only a definite FALSE is a refusal.
		var refused bool
		if err := db.Raw(`SELECT COALESCE(NOT `+strings.TrimPrefix(definition, "CHECK ")+`, FALSE)
			  FROM (SELECT ?::varchar AS kind, ?::varchar AS external_id) AS row`, row.kind, row.reference).
			Scan(&refused).Error; err != nil {
			t.Fatal(err)
		}
		if refused == row.admitted {
			t.Errorf("a %s with reference %v: refused %v, want %v", row.kind, row.reference, refused, !row.admitted)
		}
	}
}
