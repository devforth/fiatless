BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 54 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

CREATE INDEX IF NOT EXISTS idx_wallets_meta_blockchain_main_wallet
    ON wallet_meta (blockchain_id, main_wallet);

DROP INDEX IF EXISTS uq_wallet_meta_blockchain;

COMMIT;
