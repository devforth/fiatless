BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 32 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 32 -- the Bitcoin UTXO lane reads its window bounds from an index.
--
-- internal/bitcoinutxo asks three questions of chain_transactions on every
-- cycle, once every 30 seconds per network, forever: the highest confirmed
-- position (the frontier), the lowest position still unconfirmed at or above
-- the cursor (the barrier), and -- since the lane learned to skip stretches
-- that hold nothing -- the lowest CONFIRMED position at or above the cursor.
--
-- All three are min/max over (blockchain_id, state, inclusion_position), and
-- the only index on that table leads with (blockchain_id, state, updated_at),
-- so EXPLAIN reports a sequential scan for each. Measured at 659 rows that is
-- 0.3 ms and nothing; the table grows without bound and the cadence does not,
-- so it is a full scan of every transaction the deployment has ever seen,
-- three times a minute, for the life of the install.
--
-- This index answers all three as an index-only scan. Nothing else changes:
-- no table, column, constraint or trigger.
CREATE INDEX idx_chain_transactions_position_by_state
    ON public.chain_transactions (blockchain_id, state, inclusion_position);

COMMIT;
