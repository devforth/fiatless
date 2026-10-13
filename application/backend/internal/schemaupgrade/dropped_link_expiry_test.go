package schemaupgrade

import (
	"strings"
	"testing"
)

const (
	droppedLinkExpirySlug = "_a_linked_leg_a_rewind_dropped_expires_and_its_case_closes"
	sweepCaseResolution   = "ALTER TABLE public.evm_sweep_reconciliation_cases\n" +
		"    DROP CONSTRAINT ck_evm_sweep_reconciliation_resolution;"
)

type droppedLinkObject struct {
	installed, signature, end string
	edits                     []struct{ old, new string }
}

// Each object the repair restates, where it was last defined, and the clauses the repair changes in it.
func droppedLinkObjects(t *testing.T) []droppedLinkObject {
	return []droppedLinkObject{
		{"50_signed_evm_legs_recover_from_chain_evidence.up.sql", sweepBroadcastSeal, "\n$$;", []struct{ old, new string }{{
			"        IF EXISTS (\n" +
				"            SELECT 1\n" +
				"              FROM public.evm_sweep_transaction_links AS link\n" +
				"             WHERE link.evm_sweep_leg_execution_id = checked_execution_id\n" +
				"        ) THEN\n" +
				"            RAISE EXCEPTION 'an expired-unsent sweep execution cannot carry a canonical transaction link'\n",
			"        -- A link to a transaction a rewind reverted claims nothing: the leg guard proved those bytes off the chain.\n" +
				"        IF EXISTS (\n" +
				"            SELECT 1\n" +
				"              FROM public.evm_sweep_transaction_links AS link\n" +
				"              JOIN public.chain_transactions AS linked\n" +
				"                ON linked.id = link.chain_transaction_id\n" +
				"               AND linked.blockchain_id = link.blockchain_id\n" +
				"             WHERE link.evm_sweep_leg_execution_id = checked_execution_id\n" +
				"               AND linked.state <> 'reverted'\n" +
				"        ) THEN\n" +
				"            RAISE EXCEPTION 'an expired-unsent sweep execution cannot carry a canonical transaction link'\n",
		}, {
			"                USING ERRCODE = '23514';\n" +
				"        END IF;\n" +
				"    ELSE\n",
			"                USING ERRCODE = '23514';\n" +
				"        END IF;\n" +
				"        -- Bytes that can never land leave nothing to reconcile: the exit closes the leg's case with it.\n" +
				"        IF EXISTS (\n" +
				"            SELECT 1\n" +
				"              FROM public.evm_sweep_reconciliation_cases AS reconciliation\n" +
				"             WHERE reconciliation.evm_sweep_leg_execution_id = checked_execution_id\n" +
				"               AND reconciliation.status <> 'resolved'\n" +
				"        ) THEN\n" +
				"            RAISE EXCEPTION 'an expired-unsent sweep execution cannot keep an open reconciliation case'\n" +
				"                USING ERRCODE = '23514';\n" +
				"        END IF;\n" +
				"    ELSE\n",
		}}},
		{migrationBySlug(t, parkedExpiryExitSlug, "up"), sweepLegTrigger, "\n$function$;", []struct{ old, new string }{{
			"           -- Parked by the expiry exit on a refused proof: it may still expire, under the proof below.\n" +
				"           OLD.status = 'operator_attention' AND\n" +
				"           OLD.attention_reason_code = 'expiry_proof_refused' AND\n",
			"           -- Parked by the expiry exit on a refused proof or exit: it may still expire, under the proof below.\n" +
				"           OLD.status = 'operator_attention' AND\n" +
				"           OLD.attention_reason_code IN ('expiry_proof_refused', 'expiry_exit_refused') AND\n",
		}}},
		{"53_a_fee_spike_spends_nothing_and_a_consumed_nonce_releases.up.sql", sweepCaseResolution, "\n    );",
			[]struct{ old, new string }{{
				"            AND resolution_code IN ('observed_exact_transaction', 'rebroadcast_accepted', 'nonce_consumed_elsewhere')\n",
				"            AND resolution_code IN ('observed_exact_transaction', 'rebroadcast_accepted', 'nonce_consumed_elsewhere',\n" +
					"                                    'expired_unsent')\n",
			}}},
		{"56_an_outage_spends_no_attempt_and_a_settled_top_up_frees_the_treasury.up.sql", sweepCaseGuard, "\n$$;",
			[]struct{ old, new string }{
				{"    consumed_exit BOOLEAN;\n", "    consumed_exit BOOLEAN;\n    expired_exit BOOLEAN;\n"},
				{"               AND allocation.status = 'replaced'\n        );\n",
					"               AND allocation.status = 'replaced'\n        );\n" +
						"    -- Version 103: a leg that expired unsent closes its open cases the same way; its bytes can never land.\n" +
						"    expired_exit := NEW.status = 'resolved' AND\n" +
						"        NEW.resolution_code IS NOT DISTINCT FROM 'expired_unsent' AND\n" +
						"        OLD.status IN ('pending','retry','operator_attention') AND\n" +
						"        NEW.attention_reason_code IS NOT DISTINCT FROM OLD.attention_reason_code AND\n" +
						"        NEW.attention_requested_at IS NOT DISTINCT FROM OLD.attention_requested_at AND\n" +
						"        NEW.lease_fencing_token = OLD.lease_fencing_token AND\n" +
						"        NEW.attempt_count = OLD.attempt_count AND\n" +
						"        NEW.last_attempt_at IS NOT DISTINCT FROM OLD.last_attempt_at AND\n" +
						"        NEW.last_safe_error_code IS NOT DISTINCT FROM OLD.last_safe_error_code AND\n" +
						"        NEW.last_error_at IS NOT DISTINCT FROM OLD.last_error_at AND\n" +
						"        NEW.safe_context = OLD.safe_context AND\n" +
						"        EXISTS (\n" +
						"            SELECT 1\n" +
						"              FROM public.evm_sweep_leg_executions AS execution\n" +
						"             WHERE execution.id = OLD.evm_sweep_leg_execution_id\n" +
						"               AND execution.status = 'expired_unsent'\n" +
						"        );\n"},
				{"AND NOT consumed_exit AND (\n", "AND NOT consumed_exit AND NOT expired_exit AND (\n"},
				{"NEW.status = 'resolved' AND consumed_exit)\n", "NEW.status = 'resolved' AND (consumed_exit OR expired_exit))\n"},
			}},
	}
}

// prove-reversible cannot see this: its up-one re-applies the repair before the dump.
func TestTheDroppedLinkExpiryRollbackRestoresWhatItReplacesVerbatim(t *testing.T) {
	down := migrationBySlug(t, droppedLinkExpirySlug, "down")
	for _, object := range droppedLinkObjects(t) {
		want := migrationFunction(t, object.installed, object.signature, object.end)
		if got := migrationFunction(t, down, object.signature, object.end); got != want {
			t.Errorf("the rollback does not restore %s's %q verbatim.\ninstalled:\n%s\n\nrestored:\n%s",
				object.installed, object.signature, want, got)
		}
	}
}

// The bodies are copied whole: each may change in the clauses named above and nowhere else.
func TestTheDroppedLinkExpiryChangesOnlyItsClauses(t *testing.T) {
	up := migrationBySlug(t, droppedLinkExpirySlug, "up")
	for _, object := range droppedLinkObjects(t) {
		want := migrationFunction(t, object.installed, object.signature, object.end)
		for _, edit := range object.edits {
			if strings.Count(want, edit.old) != 1 {
				t.Fatalf("%s's %q does not hold %q once", object.installed, object.signature, edit.old)
			}
			want = strings.Replace(want, edit.old, edit.new, 1)
		}
		if got := migrationFunction(t, up, object.signature, object.end); got != want {
			t.Errorf("%q changes more than its stated clauses:\n%s", object.signature, got)
		}
	}
}
