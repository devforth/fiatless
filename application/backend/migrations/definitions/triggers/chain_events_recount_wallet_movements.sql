-- Rule: wallet_movements follows each event whose status, finality or position changes.
-- Mechanism: kept total: AFTER UPDATE statement trigger running recount_wallet_movements_of_changed_events.
-- Without it: a movement would show a reorged or unconfirmed transfer as final.
CREATE TRIGGER chain_events_recount_wallet_movements AFTER UPDATE ON public.chain_events REFERENCING OLD TABLE AS old_events NEW TABLE AS new_events FOR EACH STATEMENT EXECUTE FUNCTION public.recount_wallet_movements_of_changed_events();
COMMENT ON TRIGGER chain_events_recount_wallet_movements ON public.chain_events IS
    'Rule: wallet_movements follows each event whose status, finality or position changes. Mechanism: kept total: '
    'AFTER UPDATE statement trigger running recount_wallet_movements_of_changed_events. Without it: a movement '
    'would show a reorged or unconfirmed transfer as final.';
