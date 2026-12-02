package schemaupgrade

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"

	"gorm.io/gorm"
)

const oldSweepsDrained = "182_the_old_sweep_engine_has_drained.up.sql"

// The cutover's guard: while the old sweep engine left any leg live the upgrade refuses by name, one arm per table, and
// a drained engine, its finished rows and its sessions and unreserved items left in place, upgrades.
func TestTheCutoverRefusesWhileTheOldSweepEngineHasALiveLeg(t *testing.T) {
	t.Parallel()
	arms := []struct{ table, live, ended, named string }{
		{"evm_sweep_fee_reservations", "active", "released", "a fee hold is active"},
		{"evm_sweep_leg_executions", "reconciliation_required", "settled", "a leg is not terminal"},
		{"evm_sweep_nonce_allocations", "broadcast", "confirmed", "a nonce is live"},
		{"evm_sweep_reconciliation_cases", "operator_attention", "resolved", "a case is unresolved"},
		{"evm_sweep_canonical_reorg_cases", "reappeared", "resolved", "a case is unresolved"},
	}
	for _, arm := range arms {
		t.Run(arm.table, func(t *testing.T) {
			t.Parallel()
			db := testutil.NewPostgresDB(t)
			err := upgradeOver(t, db, map[string]string{arm.table: arm.live})
			if err == nil || !strings.Contains(err.Error(), "old_sweeps_not_drained") ||
				!strings.Contains(err.Error(), arm.table+": "+arm.named) {
				t.Fatalf("an upgrade over a %s %s = %v, want old_sweeps_not_drained naming %s", arm.live, arm.table,
					err, arm.table)
			}
			// Its own arm alone: the other tables are empty, so a second name would be another arm misfiring.
			if strings.Count(err.Error(), "evm_sweep_") != 1 {
				t.Fatalf("the refusal names more than its own arm: %v", err)
			}
		})
	}
	t.Run("a drained engine", func(t *testing.T) {
		t.Parallel()
		db := testutil.NewPostgresDB(t)
		ended := map[string]string{"evm_sweep_sessions": "planned", "evm_sweep_items": "queued"}
		for _, arm := range arms {
			ended[arm.table] = arm.ended
		}
		if err := upgradeOver(t, db, ended); err != nil {
			t.Fatalf("an upgrade over a drained engine refused: %v", err)
		}
	})
}

// The old engine's permanent parks, in the shapes it left them: each counts as drained once it proves nothing can land,
// at the cutover and at the drop. A park with bytes on a nonce nothing proves taken at a confirmed block, or another
// kind of attention, still refuses.
func TestAParkThatProvesNothingCanLandIsDrained(t *testing.T) {
	t.Parallel()
	for _, park := range []struct {
		name, reason, signedOn string
		proof                  parkProof
		drained                bool
	}{
		{"an unsigned expired plan", "plan_expired_unsigned", "", noProof, true},
		{"a leg whose nonce another transaction took", "nonce_consumed_elsewhere", "replaced", noProof, true},
		// A reorged top-up's allocation stays confirmed: only the proof says another transaction took its nonce.
		{"a reorged top-up whose nonce another transaction took", "nonce_consumed_elsewhere", "confirmed",
			confirmedProof, true},
		{"a reorged top-up the door closed", "closed_by_operator", "confirmed", confirmedProof, true},
		{"a park whose nonce nothing proves taken", "closed_by_operator", "confirmed", noProof, false},
		{"a park proven taken above the confirmed block", "nonce_consumed_elsewhere", "confirmed", unconfirmedProof,
			false},
		{"another attention", "preparation_attempts_exhausted", "", noProof, false},
	} {
		pin := func(t *testing.T, tx *gorm.DB) { pinPark(t, tx, park.reason, park.signedOn, park.proof) }
		t.Run(park.name, func(t *testing.T) {
			t.Parallel()
			for migration, err := range map[string]error{
				"the cutover": upgradeOverPin(t, testutil.NewPostgresDB(t), pin),
				"the drop":    dropOldSweepTablesOver(t, pin, nil),
			} {
				refused := err != nil && strings.Contains(err.Error(),
					"old_sweeps_not_drained: evm_sweep_leg_executions: a leg is not terminal")
				if refused == park.drained || (err != nil && !refused) {
					t.Fatalf("%s over %s = %v, want drained %t", migration, park.name, err, park.drained)
				}
			}
		})
	}
}

// Whether a proof, at a block the chain has confirmed or above it, says another transaction took the park's nonce.
type parkProof int

const (
	noProof parkProof = iota
	confirmedProof
	unconfirmedProof
)

// A leg parked for reason, its bytes signed on a nonce allocation at signedOn ("" signs nothing), and proof of that
// nonce taken.
func pinPark(t *testing.T, tx *gorm.DB, reason, signedOn string, proof parkProof) {
	t.Helper()
	leg := uuid.New()
	pinRow(t, tx, "evm_sweep_leg_executions", "fcuxp", map[string]string{"id": quoted(leg),
		"status": "'operator_attention'", "attention_reason_code": quoted(reason)})
	if signedOn == "" {
		return
	}
	nonce, network, address := uuid.New(), uuid.New(), "0x00000000000000000000000000000000000000a7"
	pinRow(t, tx, "evm_sweep_nonce_allocations", "fcuxp", map[string]string{"id": quoted(nonce),
		"status": quoted(signedOn), "blockchain_id": quoted(network), "address": quoted(address), "nonce": "7"})
	pinRow(t, tx, "evm_sweep_signed_transaction_intents", "fcuxp", map[string]string{
		"evm_sweep_leg_execution_id": quoted(leg), "evm_sweep_nonce_allocation_id": quoted(nonce),
		"blockchain_id": quoted(network), "tx_hash": quoted("0x" + strings.Repeat("0a", 32))})
	if proof == noProof {
		return
	}
	// Block 100 holds the proof; a count policy of 1 confirms through the checkpoint's next position less one.
	block, policy, next := uuid.New(), uuid.New(), "102"
	if proof == unconfirmedProof {
		next = "100"
	}
	hash := quoted("0x" + strings.Repeat("0b", 32))
	pinKeptRow(t, tx, "chain_blocks", map[string]string{"id": quoted(block), "blockchain_id": quoted(network),
		"position": "100", "block_hash": hash, "status": "'canonical'"})
	pinKeptRow(t, tx, "evm_nonce_consumption_proofs", map[string]string{"blockchain_id": quoted(network),
		"address": quoted(address), "nonce": "7", "block_id": quoted(block), "block_position": "100",
		"block_hash": hash})
	pinKeptRow(t, tx, "chain_sync_checkpoints", map[string]string{"blockchain_id": quoted(network),
		"stream": "'live:evm:canonical:v1'", "next_position": next, "scanner_stale": "false"})
	pinKeptRow(t, tx, "confirmation_policies", map[string]string{"id": quoted(policy), "version": "1",
		"blockchain_id": quoted(network), "mode": "'count'", "required_confirmation_count": "1",
		"activated_at": "now()"})
	pinKeptRow(t, tx, "confirmation_policy_heads", map[string]string{"blockchain_id": quoted(network),
		"policy_id": quoted(policy), "policy_version": "1", "activated_at": "now()"})
}

// The drain migration over what pin left at the version before the old engine's tables left, all rolled back.
func upgradeOverPin(t *testing.T, db *gorm.DB, pin func(*testing.T, *gorm.DB)) error {
	t.Helper()
	var upgrade error
	err := db.Transaction(func(tx *gorm.DB) error {
		beforeOldSweepSchemaDrop(t, tx)
		pin(t, tx)
		upgrade = tx.Exec(migrationBody(t, oldSweepsDrained)).Error
		return errRolledBack
	})
	if !errors.Is(err, errRolledBack) {
		t.Fatalf("the upgrade's transaction ended %v", err)
	}
	return upgrade
}

// The runbook's drain query reads the schema it describes, and counts a live leg on its network.
func TestTheCutoverRunbooksDrainQueryCountsALiveLeg(t *testing.T) {
	t.Parallel()
	page, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(t), "..", "..", "..", "docs", "runbooks",
		"sweep-cutover.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, query, found := strings.Cut(string(page), "```sql\n")
	query, _, closed := strings.Cut(query, "```")
	if !found || !closed {
		t.Fatal("the runbook holds no drain query")
	}
	db := testutil.NewPostgresDB(t)
	err = db.Transaction(func(tx *gorm.DB) error {
		// The query reads the old engine's tables: on the version before they left.
		beforeOldSweepSchemaDrop(t, tx)
		coin, chain, network := uuid.New(), uuid.New(), uuid.New()
		mustExec(t, tx, `INSERT INTO coins (id, code, name, symbol) VALUES (?, 'drn', 'Drain', 'DRN')`, coin)
		mustExec(t, tx, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
			VALUES (?, 'drn', 'Drain Chain', 'DRN', ?, true)`, chain, coin)
		mustExec(t, tx, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
			VALUES (?, ?, 'Drain test', 'DRN', 'testnet')`, network, chain)
		pinOldSweepRow(t, tx, "evm_sweep_leg_executions", "broadcast")
		// Beside it a park that proves nothing can land, which the query counts as drained, as the migrations do.
		pinPark(t, tx, "plan_expired_unsigned", "", noProof)
		mustExec(t, tx, `UPDATE evm_sweep_leg_executions SET blockchain_id = ?`, network)
		var rows []struct {
			Network string `gorm:"column:network"`
			Live    int64  `gorm:"column:live"`
		}
		if err := tx.Raw(query).Scan(&rows).Error; err != nil {
			t.Fatalf("run the runbook's drain query: %v", err)
		}
		if len(rows) != 1 || rows[0].Network != "Drain test" || rows[0].Live != 1 {
			t.Fatalf("the drain query answers %+v, want the one live leg on its network", rows)
		}
		return errRolledBack
	})
	if !errors.Is(err, errRolledBack) {
		t.Fatal(err)
	}
}

var errRolledBack = errors.New("rolled back")

// The drain migration again over one old row per table at status, written past the table's own fences, all rolled
// back: on the version before the old engine's tables left, and the check reads nothing else.
func upgradeOver(t *testing.T, db *gorm.DB, statuses map[string]string) error {
	t.Helper()
	var upgrade error
	err := db.Transaction(func(tx *gorm.DB) error {
		beforeOldSweepSchemaDrop(t, tx)
		for table, status := range statuses {
			pinOldSweepRow(t, tx, table, status)
		}
		upgrade = tx.Exec(migrationBody(t, oldSweepsDrained)).Error
		return errRolledBack
	})
	if !errors.Is(err, errRolledBack) {
		t.Fatalf("the upgrade's transaction ended %v", err)
	}
	return upgrade
}

// A row of the old engine's table at status, its keys, checks and triggers dropped inside the caller's transaction: a
// live leg needs a whole consolidation fixture, and the check reads its status alone.
func pinOldSweepRow(t *testing.T, tx *gorm.DB, table, status string) {
	t.Helper()
	pinRow(t, tx, table, "fcuxp", map[string]string{"status": fmt.Sprintf("'%s'", status)})
}

// A row of table holding the SQL values given, the rest filled; its user triggers off and the constraints whose kinds
// fences names (pg_constraint.contype) dropped inside the caller's transaction.
func pinRow(t *testing.T, tx *gorm.DB, table, fences string, given map[string]string) {
	t.Helper()
	mustExec(t, tx, fmt.Sprintf(`ALTER TABLE public.%s DISABLE TRIGGER USER`, table))
	mustExec(t, tx, fmt.Sprintf(`
		DO $fences$
		DECLARE fence record;
		BEGIN
		    FOR fence IN SELECT conname FROM pg_constraint
		                  WHERE conrelid = 'public.%[1]s'::regclass AND strpos('%[2]s', contype::text) > 0
		    LOOP
		        EXECUTE format('ALTER TABLE public.%[1]s DROP CONSTRAINT %%I CASCADE', fence.conname);
		    END LOOP;
		END;
		$fences$`, table, fences))
	var columns []struct {
		Name string `gorm:"column:column_name"`
		Type string `gorm:"column:data_type"`
	}
	if err := tx.Raw(`
		SELECT column_name, data_type FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name = ? AND is_nullable = 'NO' AND column_default IS NULL
		 ORDER BY ordinal_position`, table).Scan(&columns).Error; err != nil {
		t.Fatalf("read %s's required columns: %v", table, err)
	}
	var names, values []string
	for name, value := range given {
		names, values = append(names, name), append(values, value)
	}
	for _, column := range columns {
		if _, set := given[column.Name]; set {
			continue
		}
		value, ok := map[string]string{
			"uuid": "gen_random_uuid()", "text": "'x'", "character varying": "'x'", "bigint": "1",
			"integer": "1", "smallint": "1", "numeric": "1", "boolean": "false", "bytea": `'\x00'::bytea`,
			"jsonb": "'{}'::jsonb", "timestamp with time zone": "now()", "timestamp without time zone": "now()",
		}[column.Type]
		if !ok {
			t.Fatalf("%s.%s is a %s the pin cannot fill", table, column.Name, column.Type)
		}
		names, values = append(names, column.Name), append(values, value)
	}
	mustExec(t, tx, fmt.Sprintf(`INSERT INTO public.%s (%s) VALUES (%s)`, table, strings.Join(names, ", "),
		strings.Join(values, ", ")))
}
