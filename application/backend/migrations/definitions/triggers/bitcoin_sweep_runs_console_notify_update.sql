-- Rule: an update of bitcoin_sweep_runs reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF status, failure_code row trigger, when ((((old.status)::text IS DISTINCT FROM
--   (new.status)::text) OR ((old.failure_code)::text IS DISTINCT FROM (new.failure_code)::text))), running
--   notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER bitcoin_sweep_runs_console_notify_update AFTER UPDATE OF status, failure_code ON public.bitcoin_sweep_runs FOR EACH ROW WHEN ((((old.status)::text IS DISTINCT FROM (new.status)::text) OR ((old.failure_code)::text IS DISTINCT FROM (new.failure_code)::text))) EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER bitcoin_sweep_runs_console_notify_update ON public.bitcoin_sweep_runs IS
    'Rule: an update of bitcoin_sweep_runs reaches the console''s live view. Mechanism: console: AFTER UPDATE OF '
    'status, failure_code row trigger, when ((((old.status)::text IS DISTINCT FROM (new.status)::text) OR '
    '((old.failure_code)::text IS DISTINCT FROM (new.failure_code)::text))), running notify_console_change. Without'
    ' it: the console would show stale payouts, balances and cases until reloaded.';
