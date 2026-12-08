-- Rule: chain_address_balances follows each event that becomes, or stops being, canonical and confirmed.
-- Mechanism: kept total: AFTER UPDATE statement trigger running count_changed_chain_address_balances.
-- Without it: an address's confirmed balance would miss a confirmation or a reorg.
CREATE TRIGGER chain_events_count_address_balances AFTER UPDATE ON public.chain_events REFERENCING OLD TABLE AS old_events NEW TABLE AS new_events FOR EACH STATEMENT EXECUTE FUNCTION public.count_changed_chain_address_balances();
COMMENT ON TRIGGER chain_events_count_address_balances ON public.chain_events IS
    'Rule: chain_address_balances follows each event that becomes, or stops being, canonical and confirmed. '
    'Mechanism: kept total: AFTER UPDATE statement trigger running count_changed_chain_address_balances. Without '
    'it: an address''s confirmed balance would miss a confirmation or a reorg.';
