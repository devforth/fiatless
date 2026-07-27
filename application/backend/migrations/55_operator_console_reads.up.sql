BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 55 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Migration 55 — the operator console's read surface.
--
-- AdminForth could see reference data and wallets, but none of the tables an
-- operator actually needs during an incident: which withdrawal is stuck, which
-- chain has halted, which reconciliation or reorg case is waiting for a human,
-- and what was done about it. Those resources ship in the same change as these
-- grants, because a resource without its grant is a console page that throws.
--
-- SELECT only, deliberately. Every state change in this system belongs to a
-- worker or to an audited operator action (fiatless clear-halt); a console
-- that could UPDATE a withdrawal would be a second writer on the money path.
GRANT SELECT ON TABLE
    audit_events,
    chain_sync_checkpoints,
    deposit_wallets,
    outbound_canonical_reorg_cases,
    outbound_reconciliation_cases,
    withdrawals
TO fiatless_admin;

COMMIT;
