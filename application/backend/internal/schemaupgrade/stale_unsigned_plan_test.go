package schemaupgrade

import (
	"context"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// prove-reversible cannot see this: its up-one re-applies the exit before the dump.
func TestTheStaleUnsignedPlanExitsDownRestoresWhatItReplacesVerbatim(t *testing.T) {
	const down = "96_a_stale_unsigned_sweep_plan_ends_at_once.down.sql"
	for _, restored := range []struct{ installed, start, end string }{
		{"93_a_reorged_top_up_whose_nonce_was_taken_ends_its_plan.up.sql",
			"FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle()", "\n$function$;"},
		{"93_a_reorged_top_up_whose_nonce_was_taken_ends_its_plan.up.sql",
			"FUNCTION public.assert_evm_sweep_execution_parent_consistency(checked_session_id uuid)", "\n$function$;"},
		{"63_an_op_stack_fee_overrun_is_recorded_not_refused.up.sql",
			"FUNCTION public.protect_evm_sweep_fee_reservation()", "\n$function$;"},
		{"53_a_fee_spike_spends_nothing_and_a_consumed_nonce_releases.up.sql",
			"ADD CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle", "(updated_at >= terminal_at))));"},
	} {
		want := migrationFunction(t, restored.installed, restored.start, restored.end)
		if got := migrationFunction(t, down, restored.start, restored.end); got != want {
			t.Errorf("the stale unsigned plan exit's down does not restore %s verbatim.\ninstalled:\n%s\n\nrestored:\n%s",
				restored.start, want, got)
		}
	}
}

// Every sweep wallet a native shortage counted returns once, audited; other codes and lanes stay.
func TestTheNativeShortageReturnFreesOnlyTheRefusalItCounted(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustExec(t, db, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Tronix', 'TRX', true)`,
		coinID, "trx-"+suffix)
	mustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	mustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'shortage return test', 'TRX', 'testnet')`, blockchainID, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0x2b6653dc",
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "shortage return test", VerificationSource: "test",
	}}, "shortage-return-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	var assetID uuid.UUID
	if err := db.Raw(`SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`, blockchainID).
		Row().Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	seed := func(lane, code, status string) uuid.UUID {
		id := uuid.New()
		mustExec(t, db, `
			INSERT INTO lane_item_quarantine (
				id, lane, item_id, chain_asset_id, blockchain_id, failure_code, consecutive_failures, status,
				first_failed_at, last_failed_at, quarantined_at
			) VALUES (?, ?, ?, ?, ?, ?, 5, ?, now(), now(), CASE WHEN ? = 'operator_attention' THEN now() END)`,
			id, lane, uuid.New(), assetID, blockchainID, code, status, status)
		return id
	}
	returned := []uuid.UUID{
		seed("sweep_item", "reservation_failed", "operator_attention"),
		seed("sweep_item", "reservation_failed", "counting"),
	}
	kept := []uuid.UUID{
		seed("sweep_item", "reservation_failed SQLSTATE 23505 uq_evm_sweep_items_active_lane", "operator_attention"),
		seed("sweep_planning", "reservation_failed", "operator_attention"),
	}

	mustExec(t, db, migrationText(t, "97_a_wallet_a_native_shortage_set_aside_returns.up.sql"))

	var left int64
	if err := db.Raw(`SELECT count(*) FROM lane_item_quarantine WHERE id IN ?`, returned).Scan(&left).Error; err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d of the shortage's set-aside rows are still there", left)
	}
	if err := db.Raw(`SELECT count(*) FROM lane_item_quarantine WHERE id IN ?`, kept).Scan(&left).Error; err != nil {
		t.Fatal(err)
	}
	if left != int64(len(kept)) {
		t.Fatalf("the return took %d rows it does not own", int64(len(kept))-left)
	}
	var audited int64
	if err := db.Raw(`
		SELECT count(*) FROM audit_events
		 WHERE actor_type = 'system' AND actor_id = 'migration-97' AND action = 'lane_items.return'
		   AND target_type = 'lane_item_quarantine' AND target_id IN ?
		   AND metadata->>'failure_code' = 'reservation_failed'`,
		[]string{returned[0].String(), returned[1].String()}).Scan(&audited).Error; err != nil {
		t.Fatal(err)
	}
	if audited != int64(len(returned)) {
		t.Fatalf("%d audit rows for %d returned wallets", audited, len(returned))
	}
}
