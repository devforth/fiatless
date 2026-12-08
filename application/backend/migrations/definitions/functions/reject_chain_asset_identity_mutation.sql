-- Rule: a chain asset's identity never changes and an asset is never deleted.
-- Mechanism: reject, before the update or delete.
-- Without it: postings and holds would point at an asset that changed under them.
CREATE OR REPLACE FUNCTION public.reject_chain_asset_identity_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'chain asset identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.id IS DISTINCT FROM NEW.id
        OR OLD.blockchain_id IS DISTINCT FROM NEW.blockchain_id
        OR OLD.asset_key IS DISTINCT FROM NEW.asset_key
        OR OLD.standard IS DISTINCT FROM NEW.standard
        OR OLD.amount_model IS DISTINCT FROM NEW.amount_model
        OR OLD.decimals IS DISTINCT FROM NEW.decimals
        OR OLD.identity IS DISTINCT FROM NEW.identity
        OR OLD.registered_revision IS DISTINCT FROM NEW.registered_revision
        OR OLD.coin_id IS DISTINCT FROM NEW.coin_id
        OR OLD.created_at IS DISTINCT FROM NEW.created_at THEN
        RAISE EXCEPTION 'chain asset identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.reject_chain_asset_identity_mutation() IS
    'Rule: a chain asset''s identity never changes and an asset is never deleted. Mechanism: reject, before the '
    'update or delete. Without it: postings and holds would point at an asset that changed under them.';

REVOKE ALL ON FUNCTION public.reject_chain_asset_identity_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_chain_asset_identity_mutation() TO fiatless_runtime;
