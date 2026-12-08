-- Rule: an update of outbound_reconciliation_cases reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF status, attention_reason_code, attention_requested_at, attempt_count,
--   last_safe_error_code, last_error_at, safe_context, resolution_code, resolution_actor_id, resolved_at row
--   trigger, when ((OLD.status, OLD.attention_reason_code, OLD.attention_requested_at, OLD.attempt_count,
--   OLD.last_safe_error_code, OLD.last_error_at, OLD.safe_context, OLD.resolution_code, OLD.resolution_actor_id,
--   OLD.resolved_at) IS DISTINCT FROM (NEW.status, NEW.attention_reason_code, NEW.attention_requested_at,
--   NEW.attempt_count, NEW.last_safe_error_code, NEW.last_error_at, NEW.safe_context, NEW.resolution_code,
--   NEW.resolution_actor_id, NEW.resolved_at)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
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
