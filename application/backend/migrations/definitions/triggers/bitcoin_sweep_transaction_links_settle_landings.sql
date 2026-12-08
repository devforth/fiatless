-- Rule: a new Bitcoin sweep transaction link settles its transactions' landings.
-- Mechanism: kept total: AFTER INSERT statement trigger running settle_landings_of_links.
-- Without it: a linked consolidation would keep waiting in the landing queue.
CREATE TRIGGER bitcoin_sweep_transaction_links_settle_landings AFTER INSERT ON public.bitcoin_sweep_transaction_links REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.settle_landings_of_links();
COMMENT ON TRIGGER bitcoin_sweep_transaction_links_settle_landings ON public.bitcoin_sweep_transaction_links IS
    'Rule: a new Bitcoin sweep transaction link settles its transactions'' landings. Mechanism: kept total: AFTER '
    'INSERT statement trigger running settle_landings_of_links. Without it: a linked consolidation would keep '
    'waiting in the landing queue.';
