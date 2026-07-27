BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 55 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

REVOKE SELECT ON TABLE
    audit_events,
    chain_sync_checkpoints,
    deposit_wallets,
    outbound_canonical_reorg_cases,
    outbound_reconciliation_cases,
    withdrawals
FROM fiatless_admin;

COMMIT;
