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

COMMENT ON FUNCTION public.notify_console_change() IS
    'Rule: a change to a row the console shows live is announced on its topic, with no row data. Mechanism: '
    'console: pg_notify on the table''s channel with a bounded payload, so it cannot fail the money write it runs '
    'inside. Without it: the console would show stale payouts, balances and cases until reloaded.';

REVOKE ALL ON FUNCTION public.notify_console_change() FROM PUBLIC;

-- Rule: an insert of audit_events reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER audit_events_console_notify AFTER INSERT ON public.audit_events FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER audit_events_console_notify ON public.audit_events IS
    'Rule: an insert of audit_events reaches the console''s live view. Mechanism: console: AFTER INSERT row trigger'
    ' running notify_console_change. Without it: the console would show stale payouts, balances and cases until '
    'reloaded.';

-- Rule: an insert of bitcoin_sweep_runs reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER bitcoin_sweep_runs_console_notify AFTER INSERT ON public.bitcoin_sweep_runs FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER bitcoin_sweep_runs_console_notify ON public.bitcoin_sweep_runs IS
    'Rule: an insert of bitcoin_sweep_runs reaches the console''s live view. Mechanism: console: AFTER INSERT row '
    'trigger running notify_console_change. Without it: the console would show stale payouts, balances and cases '
    'until reloaded.';

-- Rule: an update of bitcoin_sweep_runs reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF status, failure_code row trigger, when ((((old.status)::text IS DISTINCT FROM
--   (new.status)::text) OR ((old.failure_code)::text IS DISTINCT FROM (new.failure_code)::text))), running
--   notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER bitcoin_sweep_runs_console_notify_update AFTER UPDATE OF status, failure_code ON public.bitcoin_sweep_runs FOR EACH ROW WHEN ((((old.status)::text IS DISTINCT FROM (new.status)::text) OR ((old.failure_code)::text IS DISTINCT FROM (new.failure_code)::text))) EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER bitcoin_sweep_runs_console_notify_update ON public.bitcoin_sweep_runs IS
    'Rule: an update of bitcoin_sweep_runs reaches the console''s live view. Mechanism: console: AFTER UPDATE OF '
    'status, failure_code row trigger, when ((((old.status)::text IS DISTINCT FROM (new.status)::text) OR '
    '((old.failure_code)::text IS DISTINCT FROM (new.failure_code)::text))), running notify_console_change. Without'
    ' it: the console would show stale payouts, balances and cases until reloaded.';

-- Rule: an insert or an update of chain_assets reaches the console's live view.
-- Mechanism: console: AFTER INSERT or UPDATE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER chain_assets_console_notify AFTER INSERT OR UPDATE ON public.chain_assets FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER chain_assets_console_notify ON public.chain_assets IS
    'Rule: an insert or an update of chain_assets reaches the console''s live view. Mechanism: console: AFTER '
    'INSERT or UPDATE row trigger running notify_console_change. Without it: the console would show stale payouts, '
    'balances and cases until reloaded.';

-- Rule: an update of chain_signer_bindings reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF main_address row trigger, when (((old.main_address)::text IS DISTINCT FROM
--   (new.main_address)::text)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER chain_signer_bindings_console_notify AFTER UPDATE OF main_address ON public.chain_signer_bindings FOR EACH ROW WHEN (((old.main_address)::text IS DISTINCT FROM (new.main_address)::text)) EXECUTE FUNCTION public.notify_console_change('wallet_meta');
COMMENT ON TRIGGER chain_signer_bindings_console_notify ON public.chain_signer_bindings IS
    'Rule: an update of chain_signer_bindings reaches the console''s live view. Mechanism: console: AFTER UPDATE OF'
    ' main_address row trigger, when (((old.main_address)::text IS DISTINCT FROM (new.main_address)::text)), '
    'running notify_console_change. Without it: the console would show stale payouts, balances and cases until '
    'reloaded.';

-- Rule: an insert or a delete or an update of chain_sweep_policies reaches the console's live view.
-- Mechanism: console: AFTER INSERT or DELETE or UPDATE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER chain_sweep_policies_console_notify AFTER INSERT OR DELETE OR UPDATE ON public.chain_sweep_policies FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER chain_sweep_policies_console_notify ON public.chain_sweep_policies IS
    'Rule: an insert or a delete or an update of chain_sweep_policies reaches the console''s live view. Mechanism: '
    'console: AFTER INSERT or DELETE or UPDATE row trigger running notify_console_change. Without it: the console '
    'would show stale payouts, balances and cases until reloaded.';

-- Rule: an insert or an update of chain_sweep_switches reaches the console's live view.
-- Mechanism: console: AFTER INSERT or UPDATE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER chain_sweep_switches_console_notify AFTER INSERT OR UPDATE ON public.chain_sweep_switches FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER chain_sweep_switches_console_notify ON public.chain_sweep_switches IS
    'Rule: an insert or an update of chain_sweep_switches reaches the console''s live view. Mechanism: console: '
    'AFTER INSERT or UPDATE row trigger running notify_console_change. Without it: the console would show stale '
    'payouts, balances and cases until reloaded.';

-- Rule: an insert of chain_sync_checkpoints reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER chain_sync_checkpoints_console_notify AFTER INSERT ON public.chain_sync_checkpoints FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER chain_sync_checkpoints_console_notify ON public.chain_sync_checkpoints IS
    'Rule: an insert of chain_sync_checkpoints reaches the console''s live view. Mechanism: console: AFTER INSERT '
    'row trigger running notify_console_change. Without it: the console would show stale payouts, balances and '
    'cases until reloaded.';

-- Rule: an update of chain_sync_checkpoints reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF next_position, observed_position, safe_position, finalized_position,
--   node_heads_observed_at, last_successful_scan_at, scanner_stale, scanner_lag, halted_at, halt_reason, last_error
--   row trigger, when ((OLD.next_position, OLD.observed_position, OLD.safe_position, OLD.finalized_position,
--   OLD.node_heads_observed_at, OLD.last_successful_scan_at, OLD.scanner_stale, OLD.scanner_lag, OLD.halted_at,
--   OLD.halt_reason, OLD.last_error) IS DISTINCT FROM (NEW.next_position, NEW.observed_position, NEW.safe_position,
--   NEW.finalized_position, NEW.node_heads_observed_at, NEW.last_successful_scan_at, NEW.scanner_stale,
--   NEW.scanner_lag, NEW.halted_at, NEW.halt_reason, NEW.last_error)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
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
COMMENT ON TRIGGER chain_sync_checkpoints_console_notify_update ON public.chain_sync_checkpoints IS
    'Rule: an update of chain_sync_checkpoints reaches the console''s live view. Mechanism: console: AFTER UPDATE '
    'OF next_position, observed_position, safe_position, finalized_position, node_heads_observed_at, '
    'last_successful_scan_at, scanner_stale, scanner_lag, halted_at, halt_reason, last_error row trigger, when '
    '((OLD.next_position, OLD.observed_position, OLD.safe_position, OLD.finalized_position, '
    'OLD.node_heads_observed_at, OLD.last_successful_scan_at, OLD.scanner_stale, OLD.scanner_lag, OLD.halted_at, '
    'OLD.halt_reason, OLD.last_error) IS DISTINCT FROM (NEW.next_position, NEW.observed_position, '
    'NEW.safe_position, NEW.finalized_position, NEW.node_heads_observed_at, NEW.last_successful_scan_at, '
    'NEW.scanner_stale, NEW.scanner_lag, NEW.halted_at, NEW.halt_reason, NEW.last_error)), running '
    'notify_console_change. Without it: the console would show stale payouts, balances and cases until reloaded.';

-- Rule: an insert of chain_transactions reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER chain_transactions_console_notify AFTER INSERT ON public.chain_transactions FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER chain_transactions_console_notify ON public.chain_transactions IS
    'Rule: an insert of chain_transactions reaches the console''s live view. Mechanism: console: AFTER INSERT row '
    'trigger running notify_console_change. Without it: the console would show stale payouts, balances and cases '
    'until reloaded.';

-- Rule: an update of chain_transactions reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF state, current_confirmation_count, remaining_confirmation_count,
--   progress_percent, scanner_stale, sender_address, recipient_address, fee, confirmed_at row trigger, when
--   ((((old.state)::text IS DISTINCT FROM (new.state)::text) OR (old.current_confirmation_count IS DISTINCT FROM
--   new.current_confirmation_count) OR (old.remaining_confirmation_count IS DISTINCT FROM
--   new.remaining_confirmation_count) OR (old.progress_percent IS DISTINCT FROM new.progress_percent) OR
--   (old.scanner_stale IS DISTINCT FROM new.scanner_stale) OR (old.sender_address IS DISTINCT FROM
--   new.sender_address) OR (old.recipient_address IS DISTINCT FROM new.recipient_address) OR (old.fee IS DISTINCT
--   FROM new.fee) OR (old.confirmed_at IS DISTINCT FROM new.confirmed_at))), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER chain_transactions_console_notify_update AFTER UPDATE OF state, current_confirmation_count, remaining_confirmation_count, progress_percent, scanner_stale, sender_address, recipient_address, fee, confirmed_at ON public.chain_transactions FOR EACH ROW WHEN ((((old.state)::text IS DISTINCT FROM (new.state)::text) OR (old.current_confirmation_count IS DISTINCT FROM new.current_confirmation_count) OR (old.remaining_confirmation_count IS DISTINCT FROM new.remaining_confirmation_count) OR (old.progress_percent IS DISTINCT FROM new.progress_percent) OR (old.scanner_stale IS DISTINCT FROM new.scanner_stale) OR (old.sender_address IS DISTINCT FROM new.sender_address) OR (old.recipient_address IS DISTINCT FROM new.recipient_address) OR (old.fee IS DISTINCT FROM new.fee) OR (old.confirmed_at IS DISTINCT FROM new.confirmed_at))) EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER chain_transactions_console_notify_update ON public.chain_transactions IS
    'Rule: an update of chain_transactions reaches the console''s live view. Mechanism: console: AFTER UPDATE OF '
    'state, current_confirmation_count, remaining_confirmation_count, progress_percent, scanner_stale, '
    'sender_address, recipient_address, fee, confirmed_at row trigger, when ((((old.state)::text IS DISTINCT FROM '
    '(new.state)::text) OR (old.current_confirmation_count IS DISTINCT FROM new.current_confirmation_count) OR '
    '(old.remaining_confirmation_count IS DISTINCT FROM new.remaining_confirmation_count) OR (old.progress_percent '
    'IS DISTINCT FROM new.progress_percent) OR (old.scanner_stale IS DISTINCT FROM new.scanner_stale) OR '
    '(old.sender_address IS DISTINCT FROM new.sender_address) OR (old.recipient_address IS DISTINCT FROM '
    'new.recipient_address) OR (old.fee IS DISTINCT FROM new.fee) OR (old.confirmed_at IS DISTINCT FROM '
    'new.confirmed_at))), running notify_console_change. Without it: the console would show stale payouts, balances'
    ' and cases until reloaded.';

-- Rule: an insert of deposit_gap_incidents reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER deposit_gap_incidents_console_notify AFTER INSERT ON public.deposit_gap_incidents FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER deposit_gap_incidents_console_notify ON public.deposit_gap_incidents IS
    'Rule: an insert of deposit_gap_incidents reaches the console''s live view. Mechanism: console: AFTER INSERT '
    'row trigger running notify_console_change. Without it: the console would show stale payouts, balances and '
    'cases until reloaded.';

-- Rule: an update of deposit_gap_incidents reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF status, chain_balance, ledger_balance, delta, closed_at, credited_by,
--   credit_reason, credit_tx_hash row trigger, when ((OLD.status, OLD.chain_balance, OLD.ledger_balance, OLD.delta,
--   OLD.closed_at, OLD.credited_by, OLD.credit_reason, OLD.credit_tx_hash) IS DISTINCT FROM (NEW.status,
--   NEW.chain_balance, NEW.ledger_balance, NEW.delta, NEW.closed_at, NEW.credited_by, NEW.credit_reason,
--   NEW.credit_tx_hash)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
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
COMMENT ON TRIGGER deposit_gap_incidents_console_notify_update ON public.deposit_gap_incidents IS
    'Rule: an update of deposit_gap_incidents reaches the console''s live view. Mechanism: console: AFTER UPDATE OF'
    ' status, chain_balance, ledger_balance, delta, closed_at, credited_by, credit_reason, credit_tx_hash row '
    'trigger, when ((OLD.status, OLD.chain_balance, OLD.ledger_balance, OLD.delta, OLD.closed_at, OLD.credited_by, '
    'OLD.credit_reason, OLD.credit_tx_hash) IS DISTINCT FROM (NEW.status, NEW.chain_balance, NEW.ledger_balance, '
    'NEW.delta, NEW.closed_at, NEW.credited_by, NEW.credit_reason, NEW.credit_tx_hash)), running '
    'notify_console_change. Without it: the console would show stale payouts, balances and cases until reloaded.';

-- Rule: an insert of deposit_wallets reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER deposit_wallets_console_notify AFTER INSERT ON public.deposit_wallets FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER deposit_wallets_console_notify ON public.deposit_wallets IS
    'Rule: an insert of deposit_wallets reaches the console''s live view. Mechanism: console: AFTER INSERT row '
    'trigger running notify_console_change. Without it: the console would show stale payouts, balances and cases '
    'until reloaded.';

-- Rule: an update of deposit_wallets reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF status, address, actual_address_type, history_sync_status,
--   history_sync_failure_code, history_sync_failure_message, history_sync_completed_at row trigger, when
--   ((((old.status)::text IS DISTINCT FROM (new.status)::text) OR (old.address IS DISTINCT FROM new.address) OR
--   ((old.actual_address_type)::text IS DISTINCT FROM (new.actual_address_type)::text) OR
--   ((old.history_sync_status)::text IS DISTINCT FROM (new.history_sync_status)::text) OR
--   ((old.history_sync_failure_code)::text IS DISTINCT FROM (new.history_sync_failure_code)::text) OR
--   (old.history_sync_failure_message IS DISTINCT FROM new.history_sync_failure_message) OR
--   (old.history_sync_completed_at IS DISTINCT FROM new.history_sync_completed_at))), running
--   notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER deposit_wallets_console_notify_update AFTER UPDATE OF status, address, actual_address_type, history_sync_status, history_sync_failure_code, history_sync_failure_message, history_sync_completed_at ON public.deposit_wallets FOR EACH ROW WHEN ((((old.status)::text IS DISTINCT FROM (new.status)::text) OR (old.address IS DISTINCT FROM new.address) OR ((old.actual_address_type)::text IS DISTINCT FROM (new.actual_address_type)::text) OR ((old.history_sync_status)::text IS DISTINCT FROM (new.history_sync_status)::text) OR ((old.history_sync_failure_code)::text IS DISTINCT FROM (new.history_sync_failure_code)::text) OR (old.history_sync_failure_message IS DISTINCT FROM new.history_sync_failure_message) OR (old.history_sync_completed_at IS DISTINCT FROM new.history_sync_completed_at))) EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER deposit_wallets_console_notify_update ON public.deposit_wallets IS
    'Rule: an update of deposit_wallets reaches the console''s live view. Mechanism: console: AFTER UPDATE OF '
    'status, address, actual_address_type, history_sync_status, history_sync_failure_code, '
    'history_sync_failure_message, history_sync_completed_at row trigger, when ((((old.status)::text IS DISTINCT '
    'FROM (new.status)::text) OR (old.address IS DISTINCT FROM new.address) OR ((old.actual_address_type)::text IS '
    'DISTINCT FROM (new.actual_address_type)::text) OR ((old.history_sync_status)::text IS DISTINCT FROM '
    '(new.history_sync_status)::text) OR ((old.history_sync_failure_code)::text IS DISTINCT FROM '
    '(new.history_sync_failure_code)::text) OR (old.history_sync_failure_message IS DISTINCT FROM '
    'new.history_sync_failure_message) OR (old.history_sync_completed_at IS DISTINCT FROM '
    'new.history_sync_completed_at))), running notify_console_change. Without it: the console would show stale '
    'payouts, balances and cases until reloaded.';

-- Rule: an insert of ledger_postings reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER ledger_postings_console_notify AFTER INSERT ON public.ledger_postings FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER ledger_postings_console_notify ON public.ledger_postings IS
    'Rule: an insert of ledger_postings reaches the console''s live view. Mechanism: console: AFTER INSERT row '
    'trigger running notify_console_change. Without it: the console would show stale payouts, balances and cases '
    'until reloaded.';

-- Rule: an insert or an update of market_rate_observations reaches the console's live view.
-- Mechanism: console: AFTER INSERT or UPDATE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER market_rate_observations_console_notify AFTER INSERT OR UPDATE ON public.market_rate_observations FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER market_rate_observations_console_notify ON public.market_rate_observations IS
    'Rule: an insert or an update of market_rate_observations reaches the console''s live view. Mechanism: console:'
    ' AFTER INSERT or UPDATE row trigger running notify_console_change. Without it: the console would show stale '
    'payouts, balances and cases until reloaded.';

-- Rule: an insert of market_rate_provider_polls reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER market_rate_provider_polls_console_notify AFTER INSERT ON public.market_rate_provider_polls FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER market_rate_provider_polls_console_notify ON public.market_rate_provider_polls IS
    'Rule: an insert of market_rate_provider_polls reaches the console''s live view. Mechanism: console: AFTER '
    'INSERT row trigger running notify_console_change. Without it: the console would show stale payouts, balances '
    'and cases until reloaded.';

-- Rule: an update of market_rate_provider_polls reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF next_poll_at, last_attempt_at, last_success_at, last_error_code,
--   consecutive_failures row trigger, when ((OLD.next_poll_at, OLD.last_attempt_at, OLD.last_success_at,
--   OLD.last_error_code, OLD.consecutive_failures) IS DISTINCT FROM (NEW.next_poll_at, NEW.last_attempt_at,
--   NEW.last_success_at, NEW.last_error_code, NEW.consecutive_failures)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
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
COMMENT ON TRIGGER market_rate_provider_polls_console_notify_update ON public.market_rate_provider_polls IS
    'Rule: an update of market_rate_provider_polls reaches the console''s live view. Mechanism: console: AFTER '
    'UPDATE OF next_poll_at, last_attempt_at, last_success_at, last_error_code, consecutive_failures row trigger, '
    'when ((OLD.next_poll_at, OLD.last_attempt_at, OLD.last_success_at, OLD.last_error_code, '
    'OLD.consecutive_failures) IS DISTINCT FROM (NEW.next_poll_at, NEW.last_attempt_at, NEW.last_success_at, '
    'NEW.last_error_code, NEW.consecutive_failures)), running notify_console_change. Without it: the console would '
    'show stale payouts, balances and cases until reloaded.';

-- Rule: an insert or an update of market_rate_source_states reaches the console's live view.
-- Mechanism: console: AFTER INSERT or UPDATE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER market_rate_source_states_console_notify AFTER INSERT OR UPDATE ON public.market_rate_source_states FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER market_rate_source_states_console_notify ON public.market_rate_source_states IS
    'Rule: an insert or an update of market_rate_source_states reaches the console''s live view. Mechanism: '
    'console: AFTER INSERT or UPDATE row trigger running notify_console_change. Without it: the console would show '
    'stale payouts, balances and cases until reloaded.';

-- Rule: an insert or a delete or an update of node_read_modes reaches the console's live view.
-- Mechanism: console: AFTER INSERT or DELETE or UPDATE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER node_read_modes_console_notify AFTER INSERT OR DELETE OR UPDATE ON public.node_read_modes FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER node_read_modes_console_notify ON public.node_read_modes IS
    'Rule: an insert or a delete or an update of node_read_modes reaches the console''s live view. Mechanism: '
    'console: AFTER INSERT or DELETE or UPDATE row trigger running notify_console_change. Without it: the console '
    'would show stale payouts, balances and cases until reloaded.';

-- Rule: an insert or an update of outbound_canonical_reorg_cases reaches the console's live view.
-- Mechanism: console: AFTER INSERT or UPDATE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER outbound_canonical_reorg_cases_console_notify AFTER INSERT OR UPDATE ON public.outbound_canonical_reorg_cases FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER outbound_canonical_reorg_cases_console_notify ON public.outbound_canonical_reorg_cases IS
    'Rule: an insert or an update of outbound_canonical_reorg_cases reaches the console''s live view. Mechanism: '
    'console: AFTER INSERT or UPDATE row trigger running notify_console_change. Without it: the console would show '
    'stale payouts, balances and cases until reloaded.';

-- Rule: an insert of outbound_reconciliation_cases reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER outbound_reconciliation_cases_console_notify AFTER INSERT ON public.outbound_reconciliation_cases FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER outbound_reconciliation_cases_console_notify ON public.outbound_reconciliation_cases IS
    'Rule: an insert of outbound_reconciliation_cases reaches the console''s live view. Mechanism: console: AFTER '
    'INSERT row trigger running notify_console_change. Without it: the console would show stale payouts, balances '
    'and cases until reloaded.';

-- Rule: an update of outbound_reconciliation_cases reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF status, attention_reason_code, attention_requested_at, attempt_count,
--   last_safe_error_code, last_error_at, safe_context, resolution_code, resolution_actor_id, resolved_at row
--   trigger, when ((OLD.status, OLD.attention_reason_code, OLD.attention_requested_at, OLD.attempt_count,
--   OLD.last_safe_error_code, OLD.last_error_at, OLD.safe_context, OLD.resolution_code, OLD.resolution_actor_id,
--   OLD.resolved_at) IS DISTINCT FROM (NEW.status, NEW.attention_reason_code, NEW.attention_requested_at,
--   NEW.attempt_count, NEW.last_safe_error_code, NEW.last_error_at, NEW.safe_context, NEW.resolution_code,
--   NEW.resolution_actor_id, NEW.resolved_at)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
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
COMMENT ON TRIGGER outbound_reconciliation_cases_console_notify_update ON public.outbound_reconciliation_cases IS
    'Rule: an update of outbound_reconciliation_cases reaches the console''s live view. Mechanism: console: AFTER '
    'UPDATE OF status, attention_reason_code, attention_requested_at, attempt_count, last_safe_error_code, '
    'last_error_at, safe_context, resolution_code, resolution_actor_id, resolved_at row trigger, when ((OLD.status,'
    ' OLD.attention_reason_code, OLD.attention_requested_at, OLD.attempt_count, OLD.last_safe_error_code, '
    'OLD.last_error_at, OLD.safe_context, OLD.resolution_code, OLD.resolution_actor_id, OLD.resolved_at) IS '
    'DISTINCT FROM (NEW.status, NEW.attention_reason_code, NEW.attention_requested_at, NEW.attempt_count, '
    'NEW.last_safe_error_code, NEW.last_error_at, NEW.safe_context, NEW.resolution_code, NEW.resolution_actor_id, '
    'NEW.resolved_at)), running notify_console_change. Without it: the console would show stale payouts, balances '
    'and cases until reloaded.';

-- Rule: an insert of treasury_counts reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER treasury_counts_console_notify AFTER INSERT ON public.treasury_counts FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER treasury_counts_console_notify ON public.treasury_counts IS
    'Rule: an insert of treasury_counts reaches the console''s live view. Mechanism: console: AFTER INSERT row '
    'trigger running notify_console_change. Without it: the console would show stale payouts, balances and cases '
    'until reloaded.';

-- Rule: an insert of treasury_custody reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER treasury_custody_console_notify AFTER INSERT ON public.treasury_custody FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER treasury_custody_console_notify ON public.treasury_custody IS
    'Rule: an insert of treasury_custody reaches the console''s live view. Mechanism: console: AFTER INSERT row '
    'trigger running notify_console_change. Without it: the console would show stale payouts, balances and cases '
    'until reloaded.';

-- Rule: an update of treasury_custody reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF position, block_hash, source, treasury_balance, unsettled_reason,
--   treasury_counted row trigger, when ((OLD.position, OLD.block_hash, OLD.source, OLD.treasury_balance,
--   OLD.unsettled_reason, OLD.treasury_counted) IS DISTINCT FROM (NEW.position, NEW.block_hash, NEW.source,
--   NEW.treasury_balance, NEW.unsettled_reason, NEW.treasury_counted)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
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
COMMENT ON TRIGGER treasury_custody_console_notify_update ON public.treasury_custody IS
    'Rule: an update of treasury_custody reaches the console''s live view. Mechanism: console: AFTER UPDATE OF '
    'position, block_hash, source, treasury_balance, unsettled_reason, treasury_counted row trigger, when '
    '((OLD.position, OLD.block_hash, OLD.source, OLD.treasury_balance, OLD.unsettled_reason, OLD.treasury_counted) '
    'IS DISTINCT FROM (NEW.position, NEW.block_hash, NEW.source, NEW.treasury_balance, NEW.unsettled_reason, '
    'NEW.treasury_counted)), running notify_console_change. Without it: the console would show stale payouts, '
    'balances and cases until reloaded.';

-- Rule: an insert of treasury_funding_gates reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER treasury_funding_gates_console_notify AFTER INSERT ON public.treasury_funding_gates FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER treasury_funding_gates_console_notify ON public.treasury_funding_gates IS
    'Rule: an insert of treasury_funding_gates reaches the console''s live view. Mechanism: console: AFTER INSERT '
    'row trigger running notify_console_change. Without it: the console would show stale payouts, balances and '
    'cases until reloaded.';

-- Rule: an insert of treasury_funding_refusals reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER treasury_funding_refusals_console_notify AFTER INSERT ON public.treasury_funding_refusals FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER treasury_funding_refusals_console_notify ON public.treasury_funding_refusals IS
    'Rule: an insert of treasury_funding_refusals reaches the console''s live view. Mechanism: console: AFTER '
    'INSERT row trigger running notify_console_change. Without it: the console would show stale payouts, balances '
    'and cases until reloaded.';

-- Rule: an insert or an update of treasury_incidents reaches the console's live view.
-- Mechanism: console: AFTER INSERT or UPDATE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER treasury_incidents_console_notify AFTER INSERT OR UPDATE ON public.treasury_incidents FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER treasury_incidents_console_notify ON public.treasury_incidents IS
    'Rule: an insert or an update of treasury_incidents reaches the console''s live view. Mechanism: console: AFTER'
    ' INSERT or UPDATE row trigger running notify_console_change. Without it: the console would show stale payouts,'
    ' balances and cases until reloaded.';

-- Rule: an insert of treasury_payout_headroom reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER treasury_payout_headroom_console_notify AFTER INSERT ON public.treasury_payout_headroom FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER treasury_payout_headroom_console_notify ON public.treasury_payout_headroom IS
    'Rule: an insert of treasury_payout_headroom reaches the console''s live view. Mechanism: console: AFTER INSERT '
    'row trigger running notify_console_change. Without it: the console would show stale payouts, balances and '
    'cases until reloaded.';

-- Rule: an update of treasury_payout_headroom reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF fundable, covered row trigger, when ((OLD.fundable, OLD.covered) IS DISTINCT
--   FROM (NEW.fundable, NEW.covered)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER treasury_payout_headroom_console_notify_update
    AFTER UPDATE OF fundable, covered
    ON public.treasury_payout_headroom
    FOR EACH ROW
    WHEN ((OLD.fundable, OLD.covered) IS DISTINCT FROM (NEW.fundable, NEW.covered))
    EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER treasury_payout_headroom_console_notify_update ON public.treasury_payout_headroom IS
    'Rule: an update of treasury_payout_headroom reaches the console''s live view. Mechanism: console: AFTER UPDATE '
    'OF fundable, covered row trigger, when ((OLD.fundable, OLD.covered) IS DISTINCT FROM (NEW.fundable, '
    'NEW.covered)), running notify_console_change. Without it: the console would show stale payouts, balances and '
    'cases until reloaded.';

-- Rule: an insert of unrequested_arrival_incidents reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER unrequested_arrival_incidents_console_notify AFTER INSERT ON public.unrequested_arrival_incidents FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER unrequested_arrival_incidents_console_notify ON public.unrequested_arrival_incidents IS
    'Rule: an insert of unrequested_arrival_incidents reaches the console''s live view. Mechanism: console: AFTER '
    'INSERT row trigger running notify_console_change. Without it: the console would show stale payouts, balances '
    'and cases until reloaded.';

-- Rule: an update of unrequested_arrival_incidents reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF amount, status, closed_at, decided_by, decision_reason row trigger, when
--   ((OLD.amount, OLD.status, OLD.closed_at, OLD.decided_by, OLD.decision_reason) IS DISTINCT FROM (NEW.amount,
--   NEW.status, NEW.closed_at, NEW.decided_by, NEW.decision_reason)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER unrequested_arrival_incidents_console_notify_update
    AFTER UPDATE OF amount, status, closed_at, decided_by, decision_reason
    ON public.unrequested_arrival_incidents
    FOR EACH ROW
    WHEN ((OLD.amount, OLD.status, OLD.closed_at, OLD.decided_by, OLD.decision_reason)
          IS DISTINCT FROM
          (NEW.amount, NEW.status, NEW.closed_at, NEW.decided_by, NEW.decision_reason))
    EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER unrequested_arrival_incidents_console_notify_update ON public.unrequested_arrival_incidents IS
    'Rule: an update of unrequested_arrival_incidents reaches the console''s live view. Mechanism: console: AFTER '
    'UPDATE OF amount, status, closed_at, decided_by, decision_reason row trigger, when ((OLD.amount, OLD.status, '
    'OLD.closed_at, OLD.decided_by, OLD.decision_reason) IS DISTINCT FROM (NEW.amount, NEW.status, NEW.closed_at, '
    'NEW.decided_by, NEW.decision_reason)), running notify_console_change. Without it: the console would show stale'
    ' payouts, balances and cases until reloaded.';

-- Rule: an insert or a delete of unrequested_arrival_payments reaches the console's live view.
-- Mechanism: console: AFTER INSERT or DELETE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER unrequested_arrival_payments_console_notify AFTER INSERT OR DELETE ON public.unrequested_arrival_payments FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER unrequested_arrival_payments_console_notify ON public.unrequested_arrival_payments IS
    'Rule: an insert or a delete of unrequested_arrival_payments reaches the console''s live view. Mechanism: '
    'console: AFTER INSERT or DELETE row trigger running notify_console_change. Without it: the console would show '
    'stale payouts, balances and cases until reloaded.';

-- Rule: an update of unrequested_arrival_payments reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF amount row trigger, when ((old.amount IS DISTINCT FROM new.amount)), running
--   notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER unrequested_arrival_payments_console_notify_update AFTER UPDATE OF amount ON public.unrequested_arrival_payments FOR EACH ROW WHEN ((old.amount IS DISTINCT FROM new.amount)) EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER unrequested_arrival_payments_console_notify_update ON public.unrequested_arrival_payments IS
    'Rule: an update of unrequested_arrival_payments reaches the console''s live view. Mechanism: console: AFTER '
    'UPDATE OF amount row trigger, when ((old.amount IS DISTINCT FROM new.amount)), running notify_console_change. '
    'Without it: the console would show stale payouts, balances and cases until reloaded.';

-- Rule: an insert of wallet_meta reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER wallet_meta_console_notify AFTER INSERT ON public.wallet_meta FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER wallet_meta_console_notify ON public.wallet_meta IS
    'Rule: an insert of wallet_meta reaches the console''s live view. Mechanism: console: AFTER INSERT row trigger '
    'running notify_console_change. Without it: the console would show stale payouts, balances and cases until '
    'reloaded.';

-- Rule: an update of wallet_meta reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF history_sync_status, history_sync_failure_code, history_sync_failure_message,
--   history_sync_completed_at row trigger, when ((OLD.history_sync_status, OLD.history_sync_failure_code,
--   OLD.history_sync_failure_message, OLD.history_sync_completed_at) IS DISTINCT FROM (NEW.history_sync_status,
--   NEW.history_sync_failure_code, NEW.history_sync_failure_message, NEW.history_sync_completed_at)), running
--   notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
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
COMMENT ON TRIGGER wallet_meta_console_notify_update ON public.wallet_meta IS
    'Rule: an update of wallet_meta reaches the console''s live view. Mechanism: console: AFTER UPDATE OF '
    'history_sync_status, history_sync_failure_code, history_sync_failure_message, history_sync_completed_at row '
    'trigger, when ((OLD.history_sync_status, OLD.history_sync_failure_code, OLD.history_sync_failure_message, '
    'OLD.history_sync_completed_at) IS DISTINCT FROM (NEW.history_sync_status, NEW.history_sync_failure_code, '
    'NEW.history_sync_failure_message, NEW.history_sync_completed_at)), running notify_console_change. Without it: '
    'the console would show stale payouts, balances and cases until reloaded.';

-- Rule: an insert or an update of withdrawal_reservations reaches the console's live view.
-- Mechanism: console: AFTER INSERT or UPDATE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER withdrawal_reservations_console_notify AFTER INSERT OR UPDATE ON public.withdrawal_reservations FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER withdrawal_reservations_console_notify ON public.withdrawal_reservations IS
    'Rule: an insert or an update of withdrawal_reservations reaches the console''s live view. Mechanism: console: '
    'AFTER INSERT or UPDATE row trigger running notify_console_change. Without it: the console would show stale '
    'payouts, balances and cases until reloaded.';

-- Rule: an insert of withdrawals reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger, when (((new.kind)::text = 'payout'::text)), running
--   notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER withdrawals_console_notify AFTER INSERT ON public.withdrawals FOR EACH ROW WHEN (((new.kind)::text = 'payout'::text)) EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER withdrawals_console_notify ON public.withdrawals IS
    'Rule: an insert of withdrawals reaches the console''s live view. Mechanism: console: AFTER INSERT row trigger,'
    ' when (((new.kind)::text = ''payout''::text)), running notify_console_change. Without it: the console would '
    'show stale payouts, balances and cases until reloaded.';

-- Rule: an update of withdrawals reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF status, chain_transaction_id, tx_hash, attempt_count, max_attempts,
--   next_attempt_at, last_attempt_at, last_error, failure_code, failure_message, broadcast_at, completed_at row
--   trigger, when (NEW.kind = 'payout' AND (OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.attempt_count,
--   OLD.max_attempts, OLD.next_attempt_at, OLD.last_attempt_at, OLD.last_error, OLD.failure_code,
--   OLD.failure_message, OLD.broadcast_at, OLD.completed_at) IS DISTINCT FROM (NEW.status,
--   NEW.chain_transaction_id, NEW.tx_hash, NEW.attempt_count, NEW.max_attempts, NEW.next_attempt_at,
--   NEW.last_attempt_at, NEW.last_error, NEW.failure_code, NEW.failure_message, NEW.broadcast_at,
--   NEW.completed_at)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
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
COMMENT ON TRIGGER withdrawals_console_notify_update ON public.withdrawals IS
    'Rule: an update of withdrawals reaches the console''s live view. Mechanism: console: AFTER UPDATE OF status, '
    'chain_transaction_id, tx_hash, attempt_count, max_attempts, next_attempt_at, last_attempt_at, last_error, '
    'failure_code, failure_message, broadcast_at, completed_at row trigger, when (NEW.kind = ''payout'' AND '
    '(OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.attempt_count, OLD.max_attempts, OLD.next_attempt_at, '
    'OLD.last_attempt_at, OLD.last_error, OLD.failure_code, OLD.failure_message, OLD.broadcast_at, '
    'OLD.completed_at) IS DISTINCT FROM (NEW.status, NEW.chain_transaction_id, NEW.tx_hash, NEW.attempt_count, '
    'NEW.max_attempts, NEW.next_attempt_at, NEW.last_attempt_at, NEW.last_error, NEW.failure_code, '
    'NEW.failure_message, NEW.broadcast_at, NEW.completed_at)), running notify_console_change. Without it: the '
    'console would show stale payouts, balances and cases until reloaded.';

-- Rule: an insert of withdrawals reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger, when (((new.kind)::text <> 'payout'::text)), running
--   notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER withdrawals_internal_move_console_notify AFTER INSERT ON public.withdrawals FOR EACH ROW WHEN (((new.kind)::text <> 'payout'::text)) EXECUTE FUNCTION public.notify_console_change('internal_moves');
COMMENT ON TRIGGER withdrawals_internal_move_console_notify ON public.withdrawals IS
    'Rule: an insert of withdrawals reaches the console''s live view. Mechanism: console: AFTER INSERT row trigger,'
    ' when (((new.kind)::text <> ''payout''::text)), running notify_console_change. Without it: the console would '
    'show stale payouts, balances and cases until reloaded.';

-- Rule: an update of withdrawals reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF status, chain_transaction_id, tx_hash, last_error, failure_code, completed_at
--   row trigger, when (NEW.kind <> 'payout' AND (OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.last_error,
--   OLD.failure_code, OLD.completed_at) IS DISTINCT FROM (NEW.status, NEW.chain_transaction_id, NEW.tx_hash,
--   NEW.last_error, NEW.failure_code, NEW.completed_at)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER withdrawals_internal_move_console_notify_update
    AFTER UPDATE OF status, chain_transaction_id, tx_hash, last_error, failure_code, completed_at
    ON public.withdrawals
    FOR EACH ROW
    WHEN (NEW.kind <> 'payout' AND
          (OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.last_error, OLD.failure_code, OLD.completed_at)
          IS DISTINCT FROM
          (NEW.status, NEW.chain_transaction_id, NEW.tx_hash, NEW.last_error, NEW.failure_code, NEW.completed_at))
    EXECUTE FUNCTION public.notify_console_change('internal_moves');
COMMENT ON TRIGGER withdrawals_internal_move_console_notify_update ON public.withdrawals IS
    'Rule: an update of withdrawals reaches the console''s live view. Mechanism: console: AFTER UPDATE OF status, '
    'chain_transaction_id, tx_hash, last_error, failure_code, completed_at row trigger, when (NEW.kind <> '
    '''payout'' AND (OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.last_error, OLD.failure_code, '
    'OLD.completed_at) IS DISTINCT FROM (NEW.status, NEW.chain_transaction_id, NEW.tx_hash, NEW.last_error, '
    'NEW.failure_code, NEW.completed_at)), running notify_console_change. Without it: the console would show stale '
    'payouts, balances and cases until reloaded.';

-- Rule: an insert of xrpl_account_reserves reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER xrpl_account_reserves_console_notify AFTER INSERT ON public.xrpl_account_reserves FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER xrpl_account_reserves_console_notify ON public.xrpl_account_reserves IS
    'Rule: an insert of xrpl_account_reserves reaches the console''s live view. Mechanism: console: AFTER INSERT '
    'row trigger running notify_console_change. Without it: the console would show stale payouts, balances and '
    'cases until reloaded.';

-- Rule: an update of xrpl_account_reserves reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF xrp_balance_drops, owner_count, reserve_base_drops, reserve_increment_drops
--   row trigger, when ((OLD.xrp_balance_drops, OLD.owner_count, OLD.reserve_base_drops,
--   OLD.reserve_increment_drops) IS DISTINCT FROM (NEW.xrp_balance_drops, NEW.owner_count, NEW.reserve_base_drops,
--   NEW.reserve_increment_drops)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE TRIGGER xrpl_account_reserves_console_notify_update
    AFTER UPDATE OF xrp_balance_drops, owner_count, reserve_base_drops, reserve_increment_drops
    ON public.xrpl_account_reserves
    FOR EACH ROW
    WHEN ((OLD.xrp_balance_drops, OLD.owner_count, OLD.reserve_base_drops, OLD.reserve_increment_drops)
          IS DISTINCT FROM
          (NEW.xrp_balance_drops, NEW.owner_count, NEW.reserve_base_drops, NEW.reserve_increment_drops))
    EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER xrpl_account_reserves_console_notify_update ON public.xrpl_account_reserves IS
    'Rule: an update of xrpl_account_reserves reaches the console''s live view. Mechanism: console: AFTER UPDATE OF'
    ' xrp_balance_drops, owner_count, reserve_base_drops, reserve_increment_drops row trigger, when '
    '((OLD.xrp_balance_drops, OLD.owner_count, OLD.reserve_base_drops, OLD.reserve_increment_drops) IS DISTINCT '
    'FROM (NEW.xrp_balance_drops, NEW.owner_count, NEW.reserve_base_drops, NEW.reserve_increment_drops)), running '
    'notify_console_change. Without it: the console would show stale payouts, balances and cases until reloaded.';
