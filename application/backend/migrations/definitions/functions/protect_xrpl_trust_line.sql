-- Rule: an XRPL trust line observation is never deleted, keeps its identity, never moves back to an older ledger,
--   and exists only for an issued asset of its own network.
-- Mechanism: re-check only, on insert, update and delete.
-- Without it: a closed line could read as never provisioned, or a native XRP row govern issued-currency checks.
CREATE OR REPLACE FUNCTION public.protect_xrpl_trust_line() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    asset_standard TEXT;
BEGIN
    IF TG_OP = 'DELETE' THEN
        -- A deleted line reads exactly like one that was never provisioned, and
        -- the two are different facts. A closed line is recorded by observing it
        -- with a zero limit, not by removing the row.
        RAISE EXCEPTION 'XRPL trust line observations are not deleted'
            USING ERRCODE = '55000';
    END IF;
    IF TG_OP = 'UPDATE' THEN
        IF NEW.observed_ledger < OLD.observed_ledger THEN
            RAISE EXCEPTION
                'XRPL trust line for % observation moves backwards from ledger % to %',
                OLD.account_address, OLD.observed_ledger, NEW.observed_ledger
                USING ERRCODE = '55000';
        END IF;
        IF NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
           NEW.account_address IS DISTINCT FROM OLD.account_address OR
           NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id THEN
            RAISE EXCEPTION 'XRPL trust line identity is immutable'
                USING ERRCODE = '55000';
        END IF;
        RETURN NEW;
    END IF;

    SELECT asset.standard INTO asset_standard
      FROM public.chain_assets AS asset
     WHERE asset.id = NEW.chain_asset_id
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'XRPL trust line asset does not belong to this network'
            USING ERRCODE = '23503';
    END IF;
    IF asset_standard <> 'xrpl_issued' THEN
        -- XRP needs no trust line. A row here for the native asset would make
        -- every issued-currency guard below answerable for an asset it does not
        -- govern.
        RAISE EXCEPTION 'only an xrpl_issued asset has a trust line, got %', asset_standard
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_xrpl_trust_line() IS
    'Rule: an XRPL trust line observation is never deleted, keeps its identity, never moves back to an older '
    'ledger, and exists only for an issued asset of its own network. Mechanism: re-check only, on insert, update '
    'and delete. Without it: a closed line could read as never provisioned, or a native XRP row govern '
    'issued-currency checks.';

REVOKE ALL ON FUNCTION public.protect_xrpl_trust_line() FROM PUBLIC;

-- Rule: an XRPL trust line observation is never deleted, keeps its identity, never moves back to an older ledger,
--   and exists only for an issued asset of its own network.
-- Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running protect_xrpl_trust_line.
-- Without it: a closed line could read as never provisioned, or a native XRP row govern issued-currency checks.
CREATE OR REPLACE TRIGGER xrpl_trust_lines_protected BEFORE INSERT OR DELETE OR UPDATE ON public.xrpl_trust_lines FOR EACH ROW EXECUTE FUNCTION public.protect_xrpl_trust_line();
COMMENT ON TRIGGER xrpl_trust_lines_protected ON public.xrpl_trust_lines IS
    'Rule: an XRPL trust line observation is never deleted, keeps its identity, never moves back to an older '
    'ledger, and exists only for an issued asset of its own network. Mechanism: re-check only: BEFORE INSERT or '
    'DELETE or UPDATE row trigger running protect_xrpl_trust_line. Without it: a closed line could read as never '
    'provisioned, or a native XRP row govern issued-currency checks.';
