package schemarules

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// One function raises every append-only or immutable table's refusal, each trigger passing its own text.
var immutableTables = map[string]string{
	"asset_allowlist_revisions":       "asset allowlist revisions are immutable",
	"audit_events":                    "audit events are append-only",
	"bitcoin_sweep_intents":           "Bitcoin sweep intents are immutable",
	"bitcoin_sweep_transaction_links": "Bitcoin sweep transaction links are immutable",
	"bitcoin_transaction_intents":     "Bitcoin transaction intents are immutable",
	"chain_effects":                   "a chain effect never changes; only its wallet is named later",
	"chain_runtime_identities":        "chain runtime identities are immutable; insert an explicit binding before activation",
	"confirmation_policies":           "confirmation policies are immutable; create a new version",
	"evm_fee_policies":                "EVM fee policies are immutable; write the next revision",
	"history_backfill_job_assets":     "history backfill job asset snapshots are immutable",
	"ledger_postings":                 "ledger postings are append-only",
	"ledger_chain_transaction_roles":  "ledger transaction visibility links are immutable",
	"signed_transaction_intents":      "signed transaction identity and bytes are immutable",
}

// The tables whose trigger watches some columns only: any other may still be written.
var immutableColumns = map[string]string{
	"chain_effects": "blockchain_id,event_id,chain_asset_id,address,amount,kind",
}

// The arm-coverage floor sees one arm for all of them, so each table's refusal is proved here: an UPDATE and a
// DELETE of a row are refused with 55000 and the table's own text, raised by public.reject_mutation.
func TestEveryImmutableTableRefusesItsWritesWithItsOwnText(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var wired []struct {
		Table   string `gorm:"column:table_name"`
		Trigger string `gorm:"column:trigger_name"`
		Shaped  bool   `gorm:"column:shaped"`
		Columns string `gorm:"column:columns"`
		Message string `gorm:"column:message"`
	}
	// tgtype 27: BEFORE, FOR EACH ROW, on UPDATE and DELETE; one argument, NUL-terminated in tgargs.
	if err := db.Raw(`
		SELECT c.relname AS table_name, t.tgname AS trigger_name,
		       t.tgtype = 27 AND t.tgnargs = 1 AND t.tgqual IS NULL AND t.tgenabled = 'O' AS shaped,
		       (SELECT COALESCE(string_agg(a.attname, ',' ORDER BY watched.place), '')
		          FROM unnest(t.tgattr::int2[]) WITH ORDINALITY AS watched (attnum, place)
		          JOIN pg_attribute AS a ON a.attrelid = t.tgrelid AND a.attnum = watched.attnum) AS columns,
		       convert_from(substring(t.tgargs FROM 1 FOR octet_length(t.tgargs) - 1), 'UTF8') AS message
		  FROM pg_trigger AS t
		  JOIN pg_class AS c ON c.oid = t.tgrelid
		 WHERE t.tgfoid = to_regprocedure('public.reject_mutation()') AND NOT t.tgisinternal
		 ORDER BY 1`).Scan(&wired).Error; err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, trigger := range wired {
		seen[trigger.Table] = true
		if want, listed := immutableTables[trigger.Table]; !listed || trigger.Message != want || !trigger.Shaped {
			t.Errorf("%s's %s calls reject_mutation with %q (BEFORE ROW UPDATE OR DELETE: %t), want %q",
				trigger.Table, trigger.Trigger, trigger.Message, trigger.Shaped, want)
		}
		if want := immutableColumns[trigger.Table]; trigger.Columns != want {
			t.Errorf("%s's %s watches the columns %q, want %q", trigger.Table, trigger.Trigger, trigger.Columns, want)
		}
	}
	for _, table := range slices.Sorted(maps.Keys(immutableTables)) {
		if !seen[table] {
			t.Errorf("%s has no reject_mutation trigger", table)
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	for _, trigger := range wired {
		t.Run(trigger.Table, func(t *testing.T) {
			refuseEveryWrite(t, db, trigger.Table, trigger.Trigger, trigger.Message, trigger.Columns)
		})
	}
}

// A row of the table in a transaction rolled back after: the table's other triggers off and its CHECKs and foreign
// keys dropped, so any row stands and only the trigger under test answers.
func refuseEveryWrite(t *testing.T, db *gorm.DB, table, trigger, message, watched string) {
	t.Helper()
	rolledBack := errors.New("rolled back")
	err := db.Transaction(func(tx *gorm.DB) error {
		mustExec(t, tx, `ALTER TABLE public.`+table+` DISABLE TRIGGER USER`)
		mustExec(t, tx, `ALTER TABLE public.`+table+` ENABLE TRIGGER `+trigger)
		var fences []string
		if err := tx.Raw(`SELECT conname FROM pg_constraint WHERE conrelid = ?::regclass AND contype IN ('c', 'f')`,
			"public."+table).Scan(&fences).Error; err != nil {
			return err
		}
		for _, fence := range fences {
			mustExec(t, tx, `ALTER TABLE public.`+table+` DROP CONSTRAINT `+fence)
		}
		var columns []struct {
			Name string `gorm:"column:attname"`
			Type string `gorm:"column:type"`
		}
		if err := tx.Raw(`
			SELECT attname, format_type(atttypid, atttypmod) AS type FROM pg_attribute
			 WHERE attrelid = ?::regclass AND attnum > 0 AND NOT attisdropped AND attnotnull AND NOT atthasdef
			   AND attgenerated = '' AND attidentity = '' ORDER BY attnum`, "public."+table).
			Scan(&columns).Error; err != nil {
			return err
		}
		if len(columns) == 0 {
			t.Fatalf("%s has no column to write", table)
		}
		names, values := make([]string, 0, len(columns)), make([]string, 0, len(columns))
		for _, column := range columns {
			names = append(names, column.Name)
			values = append(values, anyValueOf(column.Type))
		}
		mustExec(t, tx, `INSERT INTO public.`+table+` (`+strings.Join(names, ", ")+`) VALUES (`+
			strings.Join(values, ", ")+`)`)
		if watched == "" {
			watched = columns[0].Name
		} else {
			mustExec(t, tx, `UPDATE public.`+table+` SET wallet_id = gen_random_uuid()`)
		}
		writes := []string{`DELETE FROM public.` + table}
		for column := range strings.SplitSeq(watched, ",") {
			writes = append(writes, `UPDATE public.`+table+` SET `+column+` = `+column)
		}
		for _, write := range writes {
			if err := tx.SavePoint("write").Error; err != nil {
				return err
			}
			refusal := testutil.RequireRefusal(t, tx.Exec(write).Error, "55000", message, write)
			if refusal.Message != message || !strings.Contains(refusal.Where, "function reject_mutation()") {
				t.Errorf("%s refused with %q from %q, want %q from reject_mutation", write, refusal.Message,
					refusal.Where, message)
			}
			if err := tx.RollbackTo("write").Error; err != nil {
				return err
			}
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("write a %s row: %v", table, err)
	}
}

// A literal any column of the type accepts once its CHECKs are gone.
func anyValueOf(sqlType string) string {
	switch {
	case sqlType == "uuid":
		return "gen_random_uuid()"
	case strings.HasSuffix(sqlType, "[]"), strings.HasPrefix(sqlType, "json"):
		return "'{}'"
	case strings.HasPrefix(sqlType, "timestamp"), sqlType == "date":
		return "now()"
	case sqlType == "bytea":
		return `'\x00'`
	case sqlType == "boolean":
		return "false"
	case sqlType == "text", strings.HasPrefix(sqlType, "character"):
		return "'x'"
	default:
		return "'1'"
	}
}
