BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 22 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 22 — `fiatless approve-xrpl-issuer` is granted the INSERT it has
-- always needed.
--
-- xrpl_supported_issuers is operator policy: the exact XRPL accounts whose
-- issued currencies this deployment will hold. Two database objects read it as
-- a hard gate -- the chain_assets admission trigger raises 'XRPL issuer % is
-- not approved on this network', and xrpl_trust_line_refusal returns
-- 'issuer_is_not_approved', which internal/xrploutbound/issued.go consults
-- before signing.
--
-- Its only writer is ApproveXRPLIssuer (internal/ops/assets.go), reached from
-- the `approve-xrpl-issuer` subcommand. That binary connects as
-- fiatless_runtime and cannot be talked out of it: config.go refuses any DSN
-- whose user is not that role. And version 8 granted the table exactly
-- `GRANT SELECT ... TO fiatless_runtime` and nothing else -- not an omission
-- introduced by a later squash, since the table's original migration granted
-- the same and the writer landed in the same commit.
--
-- So the command has never worked on any deployment. Confirmed as the runtime
-- role on a live database rather than inferred from the ACL:
--
--     ERROR:  permission denied for table xrpl_supported_issuers
--
-- and with it, no XRPL issued currency can be admitted or paid out anywhere.
-- Every test that exercises this path opens its connection as
-- fiatless_schema_owner (testutil.NewPostgresDB), which is precisely why a
-- whole lane could be unreachable with a green suite. The Go test added with
-- this migration runs the approval through testutil.WithPostgresRole as
-- fiatless_runtime, so the gap cannot reopen silently.
--
-- INSERT ONLY, and NOT because a trigger covers the rest -- it does not, quite.
-- protect_xrpl_supported_issuer rejects every UPDATE (an approval is
-- immutable), but it PERMITS a DELETE when no admitted chain_assets row names
-- the issuer: that is the "withdraw it and approve again" path its own
-- exception text describes. INSERT is withheld from nothing here; UPDATE and
-- DELETE stay off because no Go code performs either, and withdrawing an
-- approval stays a deliberate schema-owner action.
GRANT INSERT ON TABLE public.xrpl_supported_issuers TO fiatless_runtime;

DO $proof$
BEGIN
    IF NOT has_table_privilege('fiatless_runtime', 'public.xrpl_supported_issuers', 'INSERT') THEN
        RAISE EXCEPTION 'migration 22 did not grant INSERT to fiatless_runtime'
            USING ERRCODE = '42501';
    END IF;
    -- The read the two gates depend on must still be there...
    IF NOT has_table_privilege('fiatless_runtime', 'public.xrpl_supported_issuers', 'SELECT') THEN
        RAISE EXCEPTION 'migration 22 disturbed the SELECT grant' USING ERRCODE = '42501';
    END IF;
    -- ...and nothing beyond INSERT may have come with it.
    IF has_table_privilege('fiatless_runtime', 'public.xrpl_supported_issuers', 'UPDATE')
       OR has_table_privilege('fiatless_runtime', 'public.xrpl_supported_issuers', 'DELETE') THEN
        RAISE EXCEPTION 'migration 22 granted more than INSERT' USING ERRCODE = '42501';
    END IF;
END;
$proof$;

COMMIT;
