-- Rule: an idempotency claim keeps its identity, and its terminal response never changes.
-- Mechanism: re-check only, before the update.
-- Without it: a retried request could get a different answer from the first.
CREATE OR REPLACE FUNCTION public.protect_idempotency_key_identity() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.idempotency_key IS DISTINCT FROM OLD.idempotency_key OR
       NEW.operation IS DISTINCT FROM OLD.operation OR
       NEW.request_hash IS DISTINCT FROM OLD.request_hash OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'idempotency claim identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.response_status IS NOT NULL AND (
       NEW.resource_id IS DISTINCT FROM OLD.resource_id OR
       NEW.response_status IS DISTINCT FROM OLD.response_status OR
       NEW.response_headers IS DISTINCT FROM OLD.response_headers OR
       NEW.response_body IS DISTINCT FROM OLD.response_body) THEN
        RAISE EXCEPTION 'terminal idempotency response snapshot is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_idempotency_key_identity() IS
    'Rule: an idempotency claim keeps its identity, and its terminal response never changes. Mechanism: re-check '
    'only, before the update. Without it: a retried request could get a different answer from the first.';

REVOKE ALL ON FUNCTION public.protect_idempotency_key_identity() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_idempotency_key_identity() TO fiatless_runtime;

-- Rule: an idempotency claim keeps its identity, and its terminal response never changes.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_idempotency_key_identity.
-- Without it: a retried request could get a different answer from the first.
CREATE OR REPLACE TRIGGER idempotency_keys_identity_immutable BEFORE UPDATE ON public.idempotency_keys FOR EACH ROW EXECUTE FUNCTION public.protect_idempotency_key_identity();
COMMENT ON TRIGGER idempotency_keys_identity_immutable ON public.idempotency_keys IS
    'Rule: an idempotency claim keeps its identity, and its terminal response never changes. Mechanism: re-check '
    'only: BEFORE UPDATE row trigger running protect_idempotency_key_identity. Without it: a retried request could '
    'get a different answer from the first.';
