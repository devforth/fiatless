-- Rule: a change to a row the console shows live is announced on its topic, with no row data.
-- Mechanism: console: pg_notify on the table's channel with a bounded payload, so it cannot fail the money write it
--   runs inside.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE FUNCTION public.notify_console_change() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    -- No row data, no dynamic SQL, a bounded payload: it runs inside money writes and must not fail them.
    PERFORM pg_catalog.pg_notify('console_changes',
        pg_catalog.json_build_object('t', COALESCE(TG_ARGV[0], TG_TABLE_NAME))::text);
    RETURN NULL;
END;
$$;

CREATE OR REPLACE TRIGGER audit_events_console_notify AFTER INSERT ON public.audit_events FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER bitcoin_sweep_runs_console_notify AFTER INSERT ON public.bitcoin_sweep_runs FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER bitcoin_sweep_runs_console_notify_update AFTER UPDATE OF status, failure_code ON public.bitcoin_sweep_runs FOR EACH ROW WHEN ((((old.status)::text IS DISTINCT FROM (new.status)::text) OR ((old.failure_code)::text IS DISTINCT FROM (new.failure_code)::text))) EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER chain_assets_console_notify AFTER INSERT OR UPDATE ON public.chain_assets FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER chain_signer_bindings_console_notify AFTER UPDATE OF main_address ON public.chain_signer_bindings FOR EACH ROW WHEN (((old.main_address)::text IS DISTINCT FROM (new.main_address)::text)) EXECUTE FUNCTION public.notify_console_change('wallet_meta');

CREATE OR REPLACE TRIGGER chain_sweep_policies_console_notify AFTER INSERT OR DELETE OR UPDATE ON public.chain_sweep_policies FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER chain_sweep_switches_console_notify AFTER INSERT OR UPDATE ON public.chain_sweep_switches FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER chain_sync_checkpoints_console_notify AFTER INSERT ON public.chain_sync_checkpoints FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER chain_sync_checkpoints_console_notify_update
    AFTER UPDATE OF next_position, observed_position, safe_position, finalized_position,
                    node_heads_observed_at, last_successful_scan_at, scanner_stale, scanner_lag,
                    halted_at, halt_reason, last_error
    ON public.chain_sync_checkpoints
    FOR EACH ROW
    WHEN ((OLD.next_position, OLD.observed_position, OLD.safe_position, OLD.finalized_position,
           OLD.node_heads_observed_at, OLD.last_successful_scan_at, OLD.scanner_stale,
           OLD.scanner_lag, OLD.halted_at, OLD.halt_reason, OLD.last_error)
          IS DISTINCT FROM
          (NEW.next_position, NEW.observed_position, NEW.safe_position, NEW.finalized_position,
           NEW.node_heads_observed_at, NEW.last_successful_scan_at, NEW.scanner_stale,
           NEW.scanner_lag, NEW.halted_at, NEW.halt_reason, NEW.last_error))
    EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER chain_transactions_console_notify AFTER INSERT ON public.chain_transactions FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER chain_transactions_console_notify_update AFTER UPDATE OF state, current_confirmation_count, remaining_confirmation_count, progress_percent, scanner_stale, sender_address, recipient_address, fee, confirmed_at ON public.chain_transactions FOR EACH ROW WHEN ((((old.state)::text IS DISTINCT FROM (new.state)::text) OR (old.current_confirmation_count IS DISTINCT FROM new.current_confirmation_count) OR (old.remaining_confirmation_count IS DISTINCT FROM new.remaining_confirmation_count) OR (old.progress_percent IS DISTINCT FROM new.progress_percent) OR (old.scanner_stale IS DISTINCT FROM new.scanner_stale) OR (old.sender_address IS DISTINCT FROM new.sender_address) OR (old.recipient_address IS DISTINCT FROM new.recipient_address) OR (old.fee IS DISTINCT FROM new.fee) OR (old.confirmed_at IS DISTINCT FROM new.confirmed_at))) EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER deposit_gap_incidents_console_notify AFTER INSERT ON public.deposit_gap_incidents FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER deposit_gap_incidents_console_notify_update
    AFTER UPDATE OF status, chain_balance, ledger_balance, delta, closed_at, credited_by, credit_reason, credit_tx_hash
    ON public.deposit_gap_incidents
    FOR EACH ROW
    WHEN ((OLD.status, OLD.chain_balance, OLD.ledger_balance, OLD.delta, OLD.closed_at, OLD.credited_by,
           OLD.credit_reason, OLD.credit_tx_hash)
          IS DISTINCT FROM
          (NEW.status, NEW.chain_balance, NEW.ledger_balance, NEW.delta, NEW.closed_at, NEW.credited_by,
           NEW.credit_reason, NEW.credit_tx_hash))
    EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER deposit_wallets_console_notify AFTER INSERT ON public.deposit_wallets FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER deposit_wallets_console_notify_update AFTER UPDATE OF status, address, actual_address_type, history_sync_status, history_sync_failure_code, history_sync_failure_message, history_sync_completed_at ON public.deposit_wallets FOR EACH ROW WHEN ((((old.status)::text IS DISTINCT FROM (new.status)::text) OR (old.address IS DISTINCT FROM new.address) OR ((old.actual_address_type)::text IS DISTINCT FROM (new.actual_address_type)::text) OR ((old.history_sync_status)::text IS DISTINCT FROM (new.history_sync_status)::text) OR ((old.history_sync_failure_code)::text IS DISTINCT FROM (new.history_sync_failure_code)::text) OR (old.history_sync_failure_message IS DISTINCT FROM new.history_sync_failure_message) OR (old.history_sync_completed_at IS DISTINCT FROM new.history_sync_completed_at))) EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER ledger_postings_console_notify AFTER INSERT ON public.ledger_postings FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER market_rate_observations_console_notify AFTER INSERT OR UPDATE ON public.market_rate_observations FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER market_rate_provider_polls_console_notify AFTER INSERT ON public.market_rate_provider_polls FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER market_rate_provider_polls_console_notify_update
    AFTER UPDATE OF next_poll_at, last_attempt_at, last_success_at, last_error_code,
                    consecutive_failures
    ON public.market_rate_provider_polls
    FOR EACH ROW
    WHEN ((OLD.next_poll_at, OLD.last_attempt_at, OLD.last_success_at, OLD.last_error_code,
           OLD.consecutive_failures)
          IS DISTINCT FROM
          (NEW.next_poll_at, NEW.last_attempt_at, NEW.last_success_at, NEW.last_error_code,
           NEW.consecutive_failures))
    EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER market_rate_source_states_console_notify AFTER INSERT OR UPDATE ON public.market_rate_source_states FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER node_read_modes_console_notify AFTER INSERT OR DELETE OR UPDATE ON public.node_read_modes FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER outbound_reconciliation_cases_console_notify AFTER INSERT ON public.outbound_reconciliation_cases FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER outbound_reconciliation_cases_console_notify_update
    AFTER UPDATE OF status, attention_reason_code, attention_requested_at, attempt_count,
                    last_safe_error_code, last_error_at, safe_context, resolution_code,
                    resolution_actor_id, resolved_at
    ON public.outbound_reconciliation_cases
    FOR EACH ROW
    WHEN ((OLD.status, OLD.attention_reason_code, OLD.attention_requested_at, OLD.attempt_count,
           OLD.last_safe_error_code, OLD.last_error_at, OLD.safe_context, OLD.resolution_code,
           OLD.resolution_actor_id, OLD.resolved_at)
          IS DISTINCT FROM
          (NEW.status, NEW.attention_reason_code, NEW.attention_requested_at, NEW.attempt_count,
           NEW.last_safe_error_code, NEW.last_error_at, NEW.safe_context, NEW.resolution_code,
           NEW.resolution_actor_id, NEW.resolved_at))
    EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER payment_holds_console_notify AFTER INSERT ON public.payment_holds FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER payment_holds_console_notify_update
    AFTER UPDATE OF status, amount, destination_address, destination_tag, reason
    ON public.payment_holds
    FOR EACH ROW
    WHEN ((OLD.status, OLD.amount, OLD.destination_address, OLD.destination_tag, OLD.reason)
          IS DISTINCT FROM
          (NEW.status, NEW.amount, NEW.destination_address, NEW.destination_tag, NEW.reason))
    EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER treasury_counts_console_notify AFTER INSERT ON public.treasury_counts FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER treasury_custody_console_notify AFTER INSERT ON public.treasury_custody FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER treasury_custody_console_notify_update
    AFTER UPDATE OF position, block_hash, source, treasury_balance, unsettled_reason, treasury_counted
    ON public.treasury_custody
    FOR EACH ROW
    WHEN ((OLD.position, OLD.block_hash, OLD.source, OLD.treasury_balance, OLD.unsettled_reason,
           OLD.treasury_counted)
          IS DISTINCT FROM
          (NEW.position, NEW.block_hash, NEW.source, NEW.treasury_balance, NEW.unsettled_reason,
           NEW.treasury_counted))
    EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER treasury_funding_gates_console_notify AFTER INSERT ON public.treasury_funding_gates FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER treasury_funding_refusals_console_notify AFTER INSERT ON public.treasury_funding_refusals FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER treasury_incidents_console_notify AFTER INSERT OR UPDATE ON public.treasury_incidents FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER treasury_payout_headroom_console_notify AFTER INSERT ON public.treasury_payout_headroom FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER treasury_payout_headroom_console_notify_update
    AFTER UPDATE OF fundable, covered
    ON public.treasury_payout_headroom
    FOR EACH ROW
    WHEN ((OLD.fundable, OLD.covered) IS DISTINCT FROM (NEW.fundable, NEW.covered))
    EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER wallet_meta_console_notify AFTER INSERT ON public.wallet_meta FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER wallet_meta_console_notify_update
    AFTER UPDATE OF history_sync_status, history_sync_failure_code, history_sync_failure_message,
                    history_sync_completed_at
    ON public.wallet_meta
    FOR EACH ROW
    WHEN ((OLD.history_sync_status, OLD.history_sync_failure_code, OLD.history_sync_failure_message,
           OLD.history_sync_completed_at)
          IS DISTINCT FROM
          (NEW.history_sync_status, NEW.history_sync_failure_code, NEW.history_sync_failure_message,
           NEW.history_sync_completed_at))
    EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER withdrawal_reservations_console_notify AFTER INSERT OR UPDATE ON public.withdrawal_reservations FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER withdrawals_console_notify AFTER INSERT ON public.withdrawals FOR EACH ROW WHEN (((new.kind)::text = 'payout'::text)) EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER withdrawals_console_notify_update
    AFTER UPDATE OF status, chain_transaction_id, tx_hash, attempt_count, max_attempts,
                    next_attempt_at, last_attempt_at, last_error, failure_code, failure_message,
                    broadcast_at, completed_at
    ON public.withdrawals
    FOR EACH ROW
    WHEN (NEW.kind = 'payout' AND
          (OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.attempt_count, OLD.max_attempts,
           OLD.next_attempt_at, OLD.last_attempt_at, OLD.last_error, OLD.failure_code,
           OLD.failure_message, OLD.broadcast_at, OLD.completed_at)
          IS DISTINCT FROM
          (NEW.status, NEW.chain_transaction_id, NEW.tx_hash, NEW.attempt_count, NEW.max_attempts,
           NEW.next_attempt_at, NEW.last_attempt_at, NEW.last_error, NEW.failure_code,
           NEW.failure_message, NEW.broadcast_at, NEW.completed_at))
    EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER withdrawals_internal_move_console_notify AFTER INSERT ON public.withdrawals FOR EACH ROW WHEN (((new.kind)::text <> 'payout'::text)) EXECUTE FUNCTION public.notify_console_change('internal_moves');

CREATE OR REPLACE TRIGGER withdrawals_internal_move_console_notify_update
    AFTER UPDATE OF status, chain_transaction_id, tx_hash, last_error, failure_code, completed_at
    ON public.withdrawals
    FOR EACH ROW
    WHEN (NEW.kind <> 'payout' AND
          (OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.last_error, OLD.failure_code, OLD.completed_at)
          IS DISTINCT FROM
          (NEW.status, NEW.chain_transaction_id, NEW.tx_hash, NEW.last_error, NEW.failure_code, NEW.completed_at))
    EXECUTE FUNCTION public.notify_console_change('internal_moves');

CREATE OR REPLACE TRIGGER xrpl_account_reserves_console_notify AFTER INSERT ON public.xrpl_account_reserves FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE TRIGGER xrpl_account_reserves_console_notify_update
    AFTER UPDATE OF xrp_balance_drops, owner_count, reserve_base_drops, reserve_increment_drops
    ON public.xrpl_account_reserves
    FOR EACH ROW
    WHEN ((OLD.xrp_balance_drops, OLD.owner_count, OLD.reserve_base_drops, OLD.reserve_increment_drops)
          IS DISTINCT FROM
          (NEW.xrp_balance_drops, NEW.owner_count, NEW.reserve_base_drops, NEW.reserve_increment_drops))
    EXECUTE FUNCTION public.notify_console_change();
