-- Rule: a transaction's kept own-spend verdicts go when it leaves or re-enters pending, or its sender or network
--   changes.
-- Mechanism: kept total, per row on chain_transactions, under the update's own row lock. It runs with JIT and
--   sequential scans off (definitions/README.md, Planner settings).
-- Without it: a confirmed payment would keep a verdict its rule no longer reads, and a sender change would be ignored.
CREATE OR REPLACE FUNCTION public.forget_pending_own_spends_of_changed_transaction() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    DELETE FROM public.pending_own_spend_verdicts AS kept WHERE kept.chain_transaction_id IN (OLD.id, NEW.id);
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.forget_pending_own_spends_of_changed_transaction() IS
    'Rule: a transaction''s kept own-spend verdicts go when it leaves or re-enters pending, or its sender or network '
    'changes. Mechanism: kept total, per row on chain_transactions, under the update''s own row lock. It runs with '
    'JIT and sequential scans off (definitions/README.md, Planner settings). Without it: a confirmed payment would '
    'keep a verdict its rule no longer reads, and a sender change would be ignored.';

REVOKE ALL ON FUNCTION public.forget_pending_own_spends_of_changed_transaction() FROM PUBLIC;

-- Rule: a transaction's kept own-spend verdicts go when it leaves or re-enters pending, or its sender or network
--   changes.
-- Mechanism: kept total: AFTER UPDATE OF id, blockchain_id, state, sender_address row trigger, when it crosses the
--   pending boundary or one of the others changed, running forget_pending_own_spends_of_changed_transaction.
-- Without it: a confirmed payment would keep a verdict its rule no longer reads, and a sender change would be ignored.
CREATE OR REPLACE TRIGGER chain_transactions_forget_pending_own_spends AFTER UPDATE OF id, blockchain_id, state, sender_address ON public.chain_transactions FOR EACH ROW WHEN ((((old.state IN ('detected', 'confirming')) IS DISTINCT FROM (new.state IN ('detected', 'confirming'))) OR ((old.id, old.blockchain_id, old.sender_address) IS DISTINCT FROM (new.id, new.blockchain_id, new.sender_address)))) EXECUTE FUNCTION public.forget_pending_own_spends_of_changed_transaction();
COMMENT ON TRIGGER chain_transactions_forget_pending_own_spends ON public.chain_transactions IS
    'Rule: a transaction''s kept own-spend verdicts go when it leaves or re-enters pending, or its sender or network '
    'changes. Mechanism: kept total: AFTER UPDATE OF id, blockchain_id, state, sender_address row trigger, when it '
    'crosses the pending boundary or one of the others changed, running '
    'forget_pending_own_spends_of_changed_transaction. Without it: a confirmed payment would keep a verdict its rule '
    'no longer reads, and a sender change would be ignored.';
