BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 35 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 35 -- a committed change to a table the console shows sends console_changes
-- the table's name, nothing else. Where workers rewrite rows for leases and
-- recalculation, an update notifies only when a column a page shows changed.
CREATE FUNCTION public.notify_console_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    -- No row data, no dynamic SQL, a bounded payload: it runs inside money writes and must not fail them.
    PERFORM pg_catalog.pg_notify('console_changes', pg_catalog.json_build_object('t', TG_TABLE_NAME)::text);
    RETURN NULL;
END;
$$;

-- In the order the workers write, so a live writer takes these locks the same way round.
CREATE TRIGGER chain_transactions_console_notify
    AFTER INSERT ON public.chain_transactions
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER chain_transactions_console_notify_update
    AFTER UPDATE OF state, current_confirmation_count, remaining_confirmation_count, progress_percent,
                    current_phase, scanner_stale, sender_address, recipient_address, fee, confirmed_at
    ON public.chain_transactions
    FOR EACH ROW
    WHEN ((OLD.state, OLD.current_confirmation_count, OLD.remaining_confirmation_count,
           OLD.progress_percent, OLD.current_phase, OLD.scanner_stale, OLD.sender_address,
           OLD.recipient_address, OLD.fee, OLD.confirmed_at)
          IS DISTINCT FROM
          (NEW.state, NEW.current_confirmation_count, NEW.remaining_confirmation_count,
           NEW.progress_percent, NEW.current_phase, NEW.scanner_stale, NEW.sender_address,
           NEW.recipient_address, NEW.fee, NEW.confirmed_at))
    EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER chain_sync_checkpoints_console_notify
    AFTER INSERT ON public.chain_sync_checkpoints
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER chain_sync_checkpoints_console_notify_update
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

CREATE TRIGGER withdrawals_console_notify
    AFTER INSERT ON public.withdrawals
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER withdrawals_console_notify_update
    AFTER UPDATE OF status, chain_transaction_id, tx_hash, attempt_count, max_attempts,
                    next_attempt_at, last_attempt_at, last_error, failure_code, failure_message,
                    broadcast_at, completed_at
    ON public.withdrawals
    FOR EACH ROW
    WHEN ((OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.attempt_count, OLD.max_attempts,
           OLD.next_attempt_at, OLD.last_attempt_at, OLD.last_error, OLD.failure_code,
           OLD.failure_message, OLD.broadcast_at, OLD.completed_at)
          IS DISTINCT FROM
          (NEW.status, NEW.chain_transaction_id, NEW.tx_hash, NEW.attempt_count, NEW.max_attempts,
           NEW.next_attempt_at, NEW.last_attempt_at, NEW.last_error, NEW.failure_code,
           NEW.failure_message, NEW.broadcast_at, NEW.completed_at))
    EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER withdrawal_reservations_console_notify
    AFTER INSERT OR UPDATE ON public.withdrawal_reservations
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER outbound_canonical_reorg_cases_console_notify
    AFTER INSERT OR UPDATE ON public.outbound_canonical_reorg_cases
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER project_asset_postings_console_notify
    AFTER INSERT ON public.project_asset_postings
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER outbound_reconciliation_cases_console_notify
    AFTER INSERT ON public.outbound_reconciliation_cases
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER outbound_reconciliation_cases_console_notify_update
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

CREATE TRIGGER deposit_wallets_console_notify
    AFTER INSERT ON public.deposit_wallets
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER deposit_wallets_console_notify_update
    AFTER UPDATE OF status, address, routing_tag, actual_address_type, attempt_count, last_error,
                    failure_code, failure_message, history_sync_status, history_sync_failure_code,
                    history_sync_failure_message, history_sync_completed_at
    ON public.deposit_wallets
    FOR EACH ROW
    WHEN ((OLD.status, OLD.address, OLD.routing_tag, OLD.actual_address_type, OLD.attempt_count,
           OLD.last_error, OLD.failure_code, OLD.failure_message, OLD.history_sync_status,
           OLD.history_sync_failure_code, OLD.history_sync_failure_message,
           OLD.history_sync_completed_at)
          IS DISTINCT FROM
          (NEW.status, NEW.address, NEW.routing_tag, NEW.actual_address_type, NEW.attempt_count,
           NEW.last_error, NEW.failure_code, NEW.failure_message, NEW.history_sync_status,
           NEW.history_sync_failure_code, NEW.history_sync_failure_message,
           NEW.history_sync_completed_at))
    EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER wallet_meta_console_notify
    AFTER INSERT ON public.wallet_meta
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER wallet_meta_console_notify_update
    AFTER UPDATE OF main_wallet, history_sync_status, history_sync_failure_code,
                    history_sync_failure_message, history_sync_completed_at
    ON public.wallet_meta
    FOR EACH ROW
    WHEN ((OLD.main_wallet, OLD.history_sync_status, OLD.history_sync_failure_code,
           OLD.history_sync_failure_message, OLD.history_sync_completed_at)
          IS DISTINCT FROM
          (NEW.main_wallet, NEW.history_sync_status, NEW.history_sync_failure_code,
           NEW.history_sync_failure_message, NEW.history_sync_completed_at))
    EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER chain_asset_states_console_notify
    AFTER INSERT OR UPDATE ON public.chain_asset_states
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER chain_sweep_policies_console_notify
    AFTER INSERT OR UPDATE OR DELETE ON public.chain_sweep_policies
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER evm_sweep_sessions_console_notify
    AFTER INSERT ON public.evm_sweep_sessions
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER evm_sweep_sessions_console_notify_update
    AFTER UPDATE OF status, failure_code, completed_at ON public.evm_sweep_sessions
    FOR EACH ROW
    WHEN ((OLD.status, OLD.failure_code, OLD.completed_at)
          IS DISTINCT FROM (NEW.status, NEW.failure_code, NEW.completed_at))
    EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER bitcoin_sweep_runs_console_notify
    AFTER INSERT ON public.bitcoin_sweep_runs
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER bitcoin_sweep_runs_console_notify_update
    AFTER UPDATE OF status, failure_code ON public.bitcoin_sweep_runs
    FOR EACH ROW
    WHEN ((OLD.status, OLD.failure_code) IS DISTINCT FROM (NEW.status, NEW.failure_code))
    EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER market_rate_provider_polls_console_notify
    AFTER INSERT ON public.market_rate_provider_polls
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER market_rate_provider_polls_console_notify_update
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

-- An upsert: a new price updates the row, so UPDATE is the common path.
CREATE TRIGGER market_rate_observations_console_notify
    AFTER INSERT OR UPDATE ON public.market_rate_observations
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER market_rate_source_states_console_notify
    AFTER INSERT OR UPDATE ON public.market_rate_source_states
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER audit_events_console_notify
    AFTER INSERT ON public.audit_events
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

COMMIT;
