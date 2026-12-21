-- Rule: wallet_activity follows a transaction that becomes or stops being reverted.
-- Mechanism: kept total, per row on chain_transactions: recounts the wallets the transaction moved. It runs with JIT
--   and sequential scans off (definitions/README.md, Planner settings).
-- Without it: the Wallets list would date a wallet by a reverted transaction, or miss one included again.
CREATE OR REPLACE FUNCTION public.recount_wallet_activity_of_reverted_transaction() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    PERFORM public.recount_wallet_activity(ARRAY(
        SELECT DISTINCT movement.wallet_id FROM public.wallet_movements AS movement
         WHERE movement.chain_transaction_id = NEW.id));
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.recount_wallet_activity_of_reverted_transaction() IS
    'Rule: wallet_activity follows a transaction that becomes or stops being reverted. Mechanism: kept total, per row '
    'on chain_transactions: recounts the wallets the transaction moved. It runs with JIT and sequential scans off '
    '(definitions/README.md, Planner settings). Without it: the Wallets list would date a wallet by a reverted '
    'transaction, or miss one included again.';

REVOKE ALL ON FUNCTION public.recount_wallet_activity_of_reverted_transaction() FROM PUBLIC;

-- Rule: wallet_activity follows a transaction that becomes or stops being reverted.
-- Mechanism: kept total: AFTER UPDATE OF state row trigger, when ((OLD.state = 'reverted') IS DISTINCT FROM
--   (NEW.state = 'reverted')), running recount_wallet_activity_of_reverted_transaction: the confirmation updates
--   never run it.
-- Without it: the Wallets list would date a wallet by a reverted transaction, or miss one included again.
CREATE OR REPLACE TRIGGER chain_transactions_recount_wallet_activity
    AFTER UPDATE OF state ON public.chain_transactions
    FOR EACH ROW
    WHEN ((OLD.state = 'reverted') IS DISTINCT FROM (NEW.state = 'reverted'))
    EXECUTE FUNCTION public.recount_wallet_activity_of_reverted_transaction();
COMMENT ON TRIGGER chain_transactions_recount_wallet_activity ON public.chain_transactions IS
    'Rule: wallet_activity follows a transaction that becomes or stops being reverted. Mechanism: kept total: AFTER '
    'UPDATE OF state row trigger, when ((OLD.state = ''reverted'') IS DISTINCT FROM (NEW.state = ''reverted'')), '
    'running recount_wallet_activity_of_reverted_transaction: the confirmation updates never run it. Without it: the '
    'Wallets list would date a wallet by a reverted transaction, or miss one included again.';
