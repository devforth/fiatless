BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 18 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Restores the 0x-prefixed spelling of the Tron sweep intent hash CHECK.
--
-- Constraint only. Like the up migration this rewrites no rows: a deployment
-- coming back down re-scans, because the hash is embedded in two UNIQUE keys
-- and hashed into two content digests that only the Go marshaller can rebuild.
-- Any Tron sweep intent still written in the native spelling is refused by the
-- restored CHECK, which is the loud failure to want -- the alternative is a row
-- that the running code cannot match.

ALTER TABLE tron_sweep_transaction_intents
    DROP CONSTRAINT tron_sweep_transaction_intents_transaction_hash_check;

ALTER TABLE tron_sweep_transaction_intents
    ADD CONSTRAINT tron_sweep_transaction_intents_transaction_hash_check
    CHECK (
        transaction_hash ~ '^0x[0-9a-f]{64}$'
        AND transaction_hash <> '0x' || repeat('0', 64)
    );

ALTER TABLE outbound_canonical_reorg_cases
    DROP CONSTRAINT outbound_canonical_reorg_cases_tx_hash_check;

ALTER TABLE outbound_canonical_reorg_cases
    ADD CONSTRAINT outbound_canonical_reorg_cases_tx_hash_check
    CHECK (
        tx_hash ~ '^0x[0-9a-f]{64}$'
        OR tx_hash ~ '^0x[0-9a-f]{128}$'
    );

COMMIT;
