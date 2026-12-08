-- Rule: an update of chain_signer_bindings reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF main_address row trigger, when (((old.main_address)::text IS DISTINCT FROM
--   (new.main_address)::text)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER chain_signer_bindings_console_notify AFTER UPDATE OF main_address ON public.chain_signer_bindings FOR EACH ROW WHEN (((old.main_address)::text IS DISTINCT FROM (new.main_address)::text)) EXECUTE FUNCTION public.notify_console_change('wallet_meta');
COMMENT ON TRIGGER chain_signer_bindings_console_notify ON public.chain_signer_bindings IS
    'Rule: an update of chain_signer_bindings reaches the console''s live view. Mechanism: console: AFTER UPDATE OF'
    ' main_address row trigger, when (((old.main_address)::text IS DISTINCT FROM (new.main_address)::text)), '
    'running notify_console_change. Without it: the console would show stale payouts, balances and cases until '
    'reloaded.';
