-- Rule: unswept_deposit_credits follows each event whose canonicality or finality changes.
-- Mechanism: kept total: AFTER UPDATE statement trigger running owe_credits_of_changed_events.
-- Without it: a credit would be swept before it confirmed, or kept after a reorg took it.
CREATE TRIGGER chain_events_owe_deposit_credits AFTER UPDATE ON public.chain_events REFERENCING OLD TABLE AS old_events NEW TABLE AS new_events FOR EACH STATEMENT EXECUTE FUNCTION public.owe_credits_of_changed_events();
COMMENT ON TRIGGER chain_events_owe_deposit_credits ON public.chain_events IS
    'Rule: unswept_deposit_credits follows each event whose canonicality or finality changes. Mechanism: kept '
    'total: AFTER UPDATE statement trigger running owe_credits_of_changed_events. Without it: a credit would be '
    'swept before it confirmed, or kept after a reorg took it.';
