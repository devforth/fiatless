BEGIN;

-- Once a canonicality transition has used this generation in an outbox key,
-- dropping it would make later same-hash cycles indistinguishable.
-- Block state writers before inspecting the drain condition. Without this
-- table lock, a concurrent confirmed/reverted transition could commit after
-- the DO statement's snapshot but before ALTER TABLE acquires its lock,
-- erasing generation evidence that has already been emitted.
LOCK TABLE chain_transactions IN SHARE ROW EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1
          FROM chain_transactions
         WHERE canonicality_generation <> 0
    ) THEN
        RAISE EXCEPTION 'cannot downgrade migration 16 after canonicality generations were assigned'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TRIGGER IF EXISTS chain_transactions_canonicality_generation_guard
    ON chain_transactions;
DROP FUNCTION IF EXISTS assign_chain_transaction_canonicality_generation();
ALTER TABLE chain_transactions DROP COLUMN canonicality_generation;

COMMIT;
