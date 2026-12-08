-- Rule: a deposit wallet keeps its command identity, and once allocated its address identity.
-- Mechanism: re-check only, before the update.
-- Without it: a deposit address could be moved to another merchant reference or customer.
CREATE OR REPLACE FUNCTION public.protect_deposit_wallet_identity() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.external_id IS DISTINCT FROM OLD.external_id OR
       NEW.accepts_all_assets IS DISTINCT FROM OLD.accepts_all_assets OR
       NEW.requested_by IS DISTINCT FROM OLD.requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'deposit wallet command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.wallet_id IS DISTINCT FROM OLD.wallet_id OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.actual_address_type IS DISTINCT FROM OLD.actual_address_type THEN
        RAISE EXCEPTION 'allocated deposit wallet identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_deposit_wallet_identity() IS
    'Rule: a deposit wallet keeps its command identity, and once allocated its address identity. Mechanism: '
    're-check only, before the update. Without it: a deposit address could be moved to another merchant reference '
    'or customer.';

REVOKE ALL ON FUNCTION public.protect_deposit_wallet_identity() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_deposit_wallet_identity() TO fiatless_runtime;
