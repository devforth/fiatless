-- Rule: the landing queues drop deleted transactions.
-- Mechanism: kept total: AFTER DELETE statement trigger running forget_landings_of_deleted_transactions.
-- Without it: the settle and link passes would chase transactions that no longer exist.
CREATE TRIGGER chain_transactions_forget_landings AFTER DELETE ON public.chain_transactions REFERENCING OLD TABLE AS deleted FOR EACH STATEMENT EXECUTE FUNCTION public.forget_landings_of_deleted_transactions();
COMMENT ON TRIGGER chain_transactions_forget_landings ON public.chain_transactions IS
    'Rule: the landing queues drop deleted transactions. Mechanism: kept total: AFTER DELETE statement trigger '
    'running forget_landings_of_deleted_transactions. Without it: the settle and link passes would chase '
    'transactions that no longer exist.';
