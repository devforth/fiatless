-- Rule: an update of market_rate_provider_polls reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF next_poll_at, last_attempt_at, last_success_at, last_error_code,
--   consecutive_failures row trigger, when ((OLD.next_poll_at, OLD.last_attempt_at, OLD.last_success_at,
--   OLD.last_error_code, OLD.consecutive_failures) IS DISTINCT FROM (NEW.next_poll_at, NEW.last_attempt_at,
--   NEW.last_success_at, NEW.last_error_code, NEW.consecutive_failures)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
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
COMMENT ON TRIGGER market_rate_provider_polls_console_notify_update ON public.market_rate_provider_polls IS
    'Rule: an update of market_rate_provider_polls reaches the console''s live view. Mechanism: console: AFTER '
    'UPDATE OF next_poll_at, last_attempt_at, last_success_at, last_error_code, consecutive_failures row trigger, '
    'when ((OLD.next_poll_at, OLD.last_attempt_at, OLD.last_success_at, OLD.last_error_code, '
    'OLD.consecutive_failures) IS DISTINCT FROM (NEW.next_poll_at, NEW.last_attempt_at, NEW.last_success_at, '
    'NEW.last_error_code, NEW.consecutive_failures)), running notify_console_change. Without it: the console would '
    'show stale payouts, balances and cases until reloaded.';
