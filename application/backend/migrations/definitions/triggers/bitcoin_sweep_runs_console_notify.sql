-- Rule: an insert of bitcoin_sweep_runs reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER bitcoin_sweep_runs_console_notify AFTER INSERT ON public.bitcoin_sweep_runs FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER bitcoin_sweep_runs_console_notify ON public.bitcoin_sweep_runs IS
    'Rule: an insert of bitcoin_sweep_runs reaches the console''s live view. Mechanism: console: AFTER INSERT row '
    'trigger running notify_console_change. Without it: the console would show stale payouts, balances and cases '
    'until reloaded.';
