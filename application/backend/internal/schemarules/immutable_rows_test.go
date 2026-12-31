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
	"chain_runtime_identities":        "chain runtime identities are immutable; insert an explicit binding before activation",
	"confirmation_policies":           "confirmation policies are immutable; create a new version",
	"evm_fee_policies":                "EVM fee policies are immutable; write the next revision",
	"history_backfill_job_assets":     "history backfill job asset snapshots are immutable",
	"ledger_postings":                 "ledger postings are append-only",
	"ledger_chain_transaction_roles":  "ledger transaction visibility links are immutable",
	"signed_transaction_intents":      "signed transaction identity and bytes are immutable",
}

// A table some of whose columns never change. Each write is SET lists run in turn on one row: the last is refused with
// the SQLSTATE and text named, or passes where none is; every one before it passes.
var guardedTables = map[string]struct {
	kept    map[string]string // columns, and the refusal of another value or NULL in any of them
	along   string            // what a kept column's change comes with, where an update without it is refused anyway
	deleted string            // the refusal of a DELETE
	writes  map[string]string
}{
	"bitcoin_sweep_broadcast_attempts": {
		kept: map[string]string{"id run_id sweep_intent_id blockchain_id attempt_token run_fencing_token provider worker_id " +
			"started_at created_at": "55000 Bitcoin sweep broadcast attempt identity is immutable"},
		deleted: "55000 Bitcoin sweep broadcast attempts cannot be deleted",
		writes:  map[string]string{"status = 'accepted', provider_reference = 'node', completed_at = now()": ""},
	},
	"bitcoin_utxo_reservations": {
		kept: map[string]string{
			"id blockchain_id withdrawal_id purpose created_by": "23514 bitcoin reservation identity is immutable",
			"reserved_amount_sat input_count":                   "23514 bitcoin reservation totals are fixed while it is active",
		},
		writes: map[string]string{"status = 'consumed', terminal_at = now(), updated_at = now()": ""},
	},
	"bitcoin_utxos": {
		kept: map[string]string{"blockchain_id txid vout amount_sat script_pubkey address observed_block_id " +
			"chain_transaction_id": "23514 bitcoin UTXO identity and value are immutable"},
		writes: map[string]string{
			"status = 'reserved', reserved_by_reservation_id = gen_random_uuid()": "",
			"status = 'spent', spent_by_reservation_id = gen_random_uuid(); spent_by_reservation_id = NULL": "23514 " +
				"the reservation a spent bitcoin UTXO was spent under is immutable",
			"spent_by_reservation_id = gen_random_uuid(); spent_by_reservation_id = gen_random_uuid()": "23514 " +
				"the reservation a spent bitcoin UTXO was spent under is immutable",
		},
	},
	"blockchains": {
		kept:   map[string]string{"id chain_id network": "55000 blockchain codec identity is immutable"},
		writes: map[string]string{"name = 'another', symbol = 'OTHER', explorer_url = NULL": ""},
	},
	"chain_assets": {
		kept: map[string]string{"id blockchain_id asset_key standard amount_model decimals identity registered_revision " +
			"coin_id created_at": "55000 chain asset identity is immutable"},
		deleted: "55000 chain asset identity is immutable",
		writes: map[string]string{`state = 'active', reason_code = NULL, deposit_enabled = true, withdraw_enabled = true,
			verified_position = 7, verification = '{"source": "test"}', updated_at = now()`: ""},
	},
	"chain_effects": {
		kept: map[string]string{"id blockchain_id event_id effect_key effect_index chain_asset_id address amount " +
			"raw_amount kind metadata": "55000 a chain effect never changes; only its wallet is named later"},
		deleted: "55000 a chain effect never changes; only its wallet is named later",
		writes:  map[string]string{"wallet_id = gen_random_uuid()": ""},
	},
	"chain_transactions": {
		writes: map[string]string{
			"succeeded = true; state = 'reverted', inclusion_block_hash = NULL": "",
			"succeeded = true; succeeded = false":                               outcomeKept,
			"succeeded = false; succeeded = true":                               outcomeKept,
			"succeeded = true; succeeded = NULL":                                outcomeKept,
			"succeeded = true; state = 'reverted'; succeeded = false":           outcomeKept,
			// It lands again, in a block that says otherwise.
			"succeeded = true; state = 'reverted'; state = 'detected', succeeded = false, inclusion_block_hash = 'b'":  "",
			"succeeded = true; state = 'reverted'; state = 'confirmed', succeeded = false, inclusion_block_hash = 'b'": outcomeKept,
			"succeeded = true; state = 'reverted'; state = 'detected', succeeded = NULL, inclusion_block_hash = 'b'":   outcomeKept,
			"succeeded = true; state = 'reverted'; state = 'detected', succeeded = false, inclusion_block_hash = NULL": outcomeKept,
			"succeeded = true, inclusion_block_hash = 'b'; state = 'detected', succeeded = false":                      outcomeKept,
		},
	},
	"chains": {
		kept:   map[string]string{"id code": "55000 chain codec identity is immutable"},
		writes: map[string]string{"name = 'another', symbol = 'OTHER', is_active = false, updated_at = now()": ""},
	},
	"deposit_wallets": {
		kept: map[string]string{"id blockchain_id external_id requested_by created_at wallet_id address " +
			"actual_address_type": "55000 deposit wallet identity is immutable"},
		writes: map[string]string{`status = 'other', history_sync_status = 'completed', history_sync_completed_at = now(),
			history_enrollment_attempts = 1, history_floor_position = 7, updated_at = now()`: ""},
	},
	"evm_account_nonce_states": {
		kept:    map[string]string{"id blockchain_id address created_at": nonceStateKept},
		deleted: "55000 EVM nonce state cannot be deleted while allocations may exist",
		writes: map[string]string{
			"next_nonce = 5, version = version + 1, updated_at = now(); next_nonce = 5, version = version + 1": "",
			"next_nonce = 5; next_nonce = 4": nonceStateKept,
		},
	},
	"evm_nonce_allocations": {
		kept: map[string]string{"id nonce_state_id blockchain_id address withdrawal_id generation nonce " +
			"allocation_fencing_token withdrawal_fencing_token allocated_by created_at": "55000 EVM nonce allocation " +
			"identity and fences are immutable"},
		deleted: "55000 EVM nonce allocations cannot be deleted or reused",
		writes: map[string]string{
			"status = 'signed', signed_at = now(); status = 'broadcast', broadcast_at = now(), updated_at = now()": "",
			"signed_at = now(); signed_at = NULL": "55000 EVM nonce allocation signed timestamp is immutable once recorded",
			"broadcast_at = now(); broadcast_at = NULL": "55000 EVM nonce allocation broadcast timestamp is immutable once " +
				"recorded",
		},
	},
	"history_backfill_jobs": {
		kept: map[string]string{"id wallet_id blockchain_id provider stream generation allowlist_revision created_at " +
			"frozen_upper_boundary": jobKept},
		writes: map[string]string{
			`status = 'running', opaque_cursor = '{"page": 2}', attempt_count = 1; status = 'pending'`: "",
			"status = 'completed'; opaque_cursor = '{\"page\": 2}'":                                    jobKept,
			"status = 'failed'; status = 'pending'":                                                    jobKept,
			"status = 'cancelled'; last_error = 'late'":                                                jobKept,
			"status = 'completed'; status = status":                                                    jobKept,
		},
	},
	"ledger_accounts": {
		kept:    map[string]string{"id blockchain_id chain_asset_id created_at": "55000 ledger account identity is immutable"},
		deleted: "55000 ledger accounts cannot be deleted",
		writes:  map[string]string{`metadata = '{"note": 1}', updated_at = now()`: ""},
	},
	"outbound_broadcast_attempts": {
		kept: map[string]string{"id signed_transaction_intent_id withdrawal_id blockchain_id attempt_number attempt_token " +
			"withdrawal_fencing_token reconciliation_case_id reconciliation_fencing_token provider worker_id started_at " +
			"created_at": "55000 outbound broadcast attempt identity is immutable"},
		deleted: "55000 outbound broadcast attempts cannot be deleted",
		writes:  map[string]string{"status = 'accepted', provider_reference = 'node', completed_at = now()": ""},
	},
	"outbound_reconciliation_cases": {
		kept: map[string]string{"id blockchain_id withdrawal_id signed_transaction_intent_id broadcast_attempt_id generation " +
			"reason_code max_attempts created_by created_at": "55000 outbound reconciliation case identity is immutable"},
		deleted: "55000 outbound reconciliation cases cannot be deleted",
		writes: map[string]string{
			"next_attempt_at = now(), last_safe_error_code = 'timeout'; status = 'cancelled', updated_at = now()": "",
			"attention_reason_code = 'a', attention_requested_at = now(); attention_reason_code = 'b'":            attentionKept,
			"attention_reason_code = 'a', attention_requested_at = now(); attention_requested_at = NULL":          attentionKept,
		},
	},
	"treasury_incidents": {
		along: incidentAcknowledged,
		kept: map[string]string{"id blockchain_id chain_transaction_id wallet_id chain_asset_id amount kind " +
			"detected_at": incidentKept},
		deleted: "55000 treasury incidents are evidence and are never deleted",
		writes: map[string]string{
			incidentAcknowledged + ", paid_no_payout = true":              "",
			"paid_no_payout = true":                                       incidentKept,
			incidentAcknowledged + "; acknowledged_by = 'another'":        incidentKept,
			incidentAcknowledged + "; acknowledgement_reason = 'another'": incidentKept,
			incidentAcknowledged + "; paid_no_payout = true":              incidentKept,
			incidentAcknowledged + "; acknowledged_at = NULL":             incidentKept,
			incidentAcknowledged + "; acknowledged_at = acknowledged_at":  incidentKept,
			incidentAcknowledged + "; amount = amount + 1":                incidentKept,
		},
	},
	"webhook_endpoints": {
		kept:    map[string]string{"id url created_at": endpointKept},
		deleted: "55000 webhook endpoints cannot be deleted; disable them instead",
		writes: map[string]string{
			`secret_version = secret_version + 1, status = 'disabled', description = 'd', events = '{a}',
				updated_at = now(); description = NULL`: "",
			"status = 'disabled'; status = 'active'":      endpointKept,
			"secret_version = secret_version - 1":         endpointKept,
			"updated_at = updated_at - interval '1 hour'": endpointKept,
		},
	},
	"withdrawal_reservations": {
		kept: map[string]string{"id withdrawal_id ledger_account_id blockchain_id chain_asset_id purpose generation amount " +
			"withdrawal_fencing_token reservation_token reserved_by created_at": "55000 withdrawal reservation identity and " +
			"amount are immutable"},
		deleted: "55000 withdrawal reservations cannot be deleted",
		writes: map[string]string{
			"status = 'released', release_reason_code = 'resigned_over_the_same_coins', released_by = 'lane', terminal_at = now()": "",
		},
	},
	"withdrawals": {
		kept: map[string]string{
			"id blockchain_id chain_asset_id kind source_wallet_id source_address max_fee_atomic after_withdrawal_id amount " +
				"destination_type destination_address destination_tag fee_policy requested_by created_at external_id " +
				"approval_reason usd_value new_destination": "55000 withdrawal command identity is immutable",
			"approved_by approved_at": "55000 a payout's approval record is set once",
		},
		writes: map[string]string{
			"last_error = 'busy', last_error_at = now(), next_attempt_at = now(), updated_at = now()": "",
		},
	},
	"xrpl_account_reserves": {
		deleted: "55000 XRPL account reserve observations are not deleted",
		writes: map[string]string{
			"observed_ledger = observed_ledger, owner_count = 3; observed_ledger = observed_ledger + 1, observed_at = now()": "",
			"observed_ledger = observed_ledger - 1": "55000 an XRPL account reserve observation never moves backwards",
		},
	},
}

const (
	outcomeKept          = "55000 known chain transaction receipt outcome is immutable"
	jobKept              = "55000 a history backfill job keeps its identity and upper boundary, and never changes once it ended"
	nonceStateKept       = "55000 an EVM nonce state keeps its identity and its next nonce never moves back"
	endpointKept         = "55000 a webhook endpoint keeps its identity and newest secret; a disabled webhook endpoint stays disabled"
	attentionKept        = "55000 operator-attention evidence is immutable once requested"
	incidentAcknowledged = "acknowledged_at = now(), acknowledged_by = 'operator', acknowledgement_reason = 'known'"
	incidentKept         = "55000 a treasury incident may only be acknowledged, once"
)

// A wallet's movements are counted for its address on its network as they land, and nothing follows a move but the
// re-bind, which runs as the schema owner. So no lane may write either: of a root it writes these and nothing else.
func TestNoLaneMovesAWallet(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var written string
	if err := db.Raw(`
		SELECT string_agg(attrelid::regclass || '.' || attname, ' ' ORDER BY attrelid::regclass::text, attnum)
		  FROM pg_attribute
		 WHERE attrelid IN ('public.wallets'::regclass, 'public.wallet_meta'::regclass) AND attnum > 0
		   AND NOT attisdropped AND has_column_privilege(?, attrelid, attnum, 'UPDATE')`, testutil.PostgresRuntimeRole).
		Row().Scan(&written); err != nil {
		t.Fatalf("read what the runtime may update of a wallet: %v", err)
	}
	if want := "wallet_meta.last_index wallet_meta.history_sync_status wallet_meta.history_sync_failure_code " +
		"wallet_meta.history_sync_failure_message wallet_meta.history_sync_completed_at " +
		"wallet_meta.history_enrollment_attempts"; written != want {
		t.Fatalf("the runtime updates %s, want %s", written, want)
	}
}

// One function refuses for all of them, so each table's refusal is proved here: an UPDATE and a
// DELETE of a row are refused with 55000 and the table's own text, raised by public.reject_mutation.
func TestEveryImmutableTableRefusesItsWritesWithItsOwnText(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var wired []struct {
		Table   string `gorm:"column:table_name"`
		Trigger string `gorm:"column:trigger_name"`
		Shaped  bool   `gorm:"column:shaped"`
		Message string `gorm:"column:message"`
	}
	// tgtype 27: BEFORE, FOR EACH ROW, on UPDATE and DELETE; one argument, NUL-terminated in tgargs.
	if err := db.Raw(`
		SELECT c.relname AS table_name, t.tgname AS trigger_name,
		       t.tgtype = 27 AND t.tgnargs = 1 AND t.tgqual IS NULL AND t.tgattr::text = '' AND t.tgenabled = 'O'
		           AS shaped,
		       convert_from(substring(t.tgargs FROM 1 FOR octet_length(t.tgargs) - 1), 'UTF8') AS message
		  FROM pg_trigger AS t
		  JOIN pg_class AS c ON c.oid = t.tgrelid
		 WHERE t.tgfoid = to_regprocedure('public.reject_mutation()') AND NOT t.tgisinternal
		 ORDER BY 1`).Scan(&wired).Error; err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, trigger := range wired {
		if _, guarded := guardedTables[trigger.Table]; guarded {
			continue
		}
		seen[trigger.Table] = true
		if want, listed := immutableTables[trigger.Table]; !listed || trigger.Message != want || !trigger.Shaped {
			t.Errorf("%s's %s calls reject_mutation with %q (BEFORE ROW UPDATE OR DELETE: %t), want %q",
				trigger.Table, trigger.Trigger, trigger.Message, trigger.Shaped, want)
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

	for _, table := range slices.Sorted(maps.Keys(immutableTables)) {
		t.Run(table, func(t *testing.T) {
			withAnyRow(t, db, table, nil, func(tx *gorm.DB, columns map[string]column) {
				first := slices.Min(slices.Collect(maps.Keys(columns)))
				for _, write := range []string{`UPDATE public.` + table + ` SET ` + first + ` = ` + first,
					`DELETE FROM public.` + table} {
					refusal := requireWrite(t, tx, write, "55000 "+immutableTables[table])
					if refusal.Message != immutableTables[table] ||
						!strings.Contains(refusal.Where, "function reject_mutation()") {
						t.Errorf("%s refused with %q from %q, want %q from reject_mutation", write, refusal.Message,
							refusal.Where, immutableTables[table])
					}
				}
			})
		})
	}
}

func TestEveryGuardedTableKeepsItsColumns(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	for _, table := range slices.Sorted(maps.Keys(guardedTables)) {
		guarded := guardedTables[table]
		refusals := map[string]string{}
		for names, refusal := range guarded.kept {
			for name := range strings.FieldsSeq(names) {
				refusals[name] = refusal
			}
		}
		kept := slices.Sorted(maps.Keys(refusals))
		t.Run(table, func(t *testing.T) {
			withAnyRow(t, db, table, kept, func(tx *gorm.DB, columns map[string]column) {
				update := `UPDATE public.` + table + ` SET `
				change := update
				if guarded.along != "" {
					change += guarded.along + ", "
				}
				for _, name := range kept {
					t.Run(name, func(t *testing.T) {
						requireWrite(t, tx, change+name+` = `+anotherValueOf(name, columns[name].Type), refusals[name])
						if !columns[name].NotNull {
							requireWrite(t, tx, change+name+` = NULL`, refusals[name])
						}
					})
				}
				if guarded.deleted != "" {
					t.Run("DELETE", func(t *testing.T) { requireWrite(t, tx, `DELETE FROM public.`+table, guarded.deleted) })
				}
				for _, writes := range slices.Sorted(maps.Keys(guarded.writes)) {
					t.Run(writes, func(t *testing.T) {
						defer savepoint(t, tx, "writes")()
						sets := strings.Split(writes, "; ")
						for i, set := range sets {
							want := ""
							if i == len(sets)-1 {
								want = guarded.writes[writes]
							}
							if want != "" {
								requireWrite(t, tx, update+set, want)
							} else if err := tx.Exec(update + set).Error; err != nil {
								t.Fatalf("%s: %v, want it allowed", set, err)
							}
						}
					})
				}
			})
		})
	}
}

// The write is refused as "<SQLSTATE> <text>" says, and leaves the row as it was.
func requireWrite(t *testing.T, tx *gorm.DB, write, want string) testutil.Refusal {
	t.Helper()
	defer savepoint(t, tx, "write")()
	code, text, _ := strings.Cut(want, " ")
	return testutil.RequireRefusal(t, tx.Exec(write).Error, code, text, write)
}

func savepoint(t *testing.T, tx *gorm.DB, name string) func() {
	t.Helper()
	if err := tx.SavePoint(name).Error; err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := tx.RollbackTo(name).Error; err != nil {
			t.Error(err)
		}
	}
}

type column struct {
	Name     string `gorm:"column:attname"`
	Type     string `gorm:"column:type"`
	NotNull  bool   `gorm:"column:attnotnull"`
	Defaults bool   `gorm:"column:atthasdef"`
}

// One row of the table in a transaction rolled back after, a value in every column that needs one or is named: the
// table's CHECKs and foreign keys dropped and every trigger off but those that keep a row, so any row stands and only
// they answer.
func withAnyRow(t *testing.T, db *gorm.DB, table string, filled []string, do func(*gorm.DB, map[string]column)) {
	t.Helper()
	rolledBack := errors.New("rolled back")
	err := db.Transaction(func(tx *gorm.DB) error {
		mustExec(t, tx, `ALTER TABLE public.`+table+` DISABLE TRIGGER USER`)
		var statements []string
		if err := tx.Raw(`
			SELECT format('ALTER TABLE %s ENABLE TRIGGER %I', t.tgrelid::regclass, t.tgname)
			  FROM pg_trigger AS t JOIN pg_proc AS p ON p.oid = t.tgfoid
			 WHERE t.tgrelid = ?::regclass AND NOT t.tgisinternal AND p.proname ~ '^(protect|reject)_'
			UNION ALL
			SELECT format('ALTER TABLE %s DROP CONSTRAINT %I', conrelid::regclass, conname)
			  FROM pg_constraint WHERE conrelid = ?::regclass AND contype IN ('c', 'f')`,
			"public."+table, "public."+table).Scan(&statements).Error; err != nil {
			return err
		}
		for _, statement := range statements {
			mustExec(t, tx, statement)
		}
		var listed []column
		if err := tx.Raw(`
			SELECT attname, format_type(atttypid, NULL) AS type, attnotnull, atthasdef FROM pg_attribute
			 WHERE attrelid = ?::regclass AND attnum > 0 AND NOT attisdropped AND attgenerated = '' AND attidentity = ''
			 ORDER BY attnum`, "public."+table).Scan(&listed).Error; err != nil {
			return err
		}
		columns := map[string]column{}
		var names, values []string
		for _, column := range listed {
			columns[column.Name] = column
			if !column.Defaults && (column.NotNull || slices.Contains(filled, column.Name)) {
				names, values = append(names, column.Name), append(values, anyValueOf(column.Type))
			}
		}
		for _, name := range filled {
			if columns[name].Name == "" {
				t.Fatalf("%s has no column %s", table, name)
			}
		}
		mustExec(t, tx, `INSERT INTO public.`+table+` (`+strings.Join(names, ", ")+`) VALUES (`+
			strings.Join(values, ", ")+`)`)
		do(tx, columns)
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

// Another value than the column holds.
func anotherValueOf(name, sqlType string) string {
	switch {
	case sqlType == "uuid":
		return "gen_random_uuid()"
	case strings.HasPrefix(sqlType, "json"):
		return `'{"other": true}'`
	case strings.HasPrefix(sqlType, "timestamp"):
		return name + " - interval '1 hour'"
	case sqlType == "bytea":
		return `'\x01'`
	case sqlType == "boolean":
		return "NOT " + name
	case sqlType == "text":
		return name + " || 'y'"
	default:
		return name + " + 1"
	}
}
