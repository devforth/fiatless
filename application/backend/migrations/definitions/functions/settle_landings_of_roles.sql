-- Rule: a new sweep role on a transaction settles its landing.
-- Mechanism: kept total, per statement on ledger_chain_transaction_roles. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a sweep's landing would keep waiting after its transaction got its role.
CREATE OR REPLACE FUNCTION public.settle_landings_of_roles() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
DECLARE
    visible uuid[];
BEGIN
    SELECT array_agg(DISTINCT role.chain_transaction_id) INTO visible FROM inserted AS role WHERE role.role = 'sweep';
    IF visible IS NOT NULL THEN
        PERFORM public.refresh_landings(visible);
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.settle_landings_of_roles() IS
    'Rule: a new sweep role on a transaction settles its landing. Mechanism: kept total, per statement on '
    'ledger_chain_transaction_roles. It runs with JIT and sequential scans off (definitions/README.md, Planner '
    'settings). Without it: a sweep''s landing would keep waiting after its transaction got its role.';

REVOKE ALL ON FUNCTION public.settle_landings_of_roles() FROM PUBLIC;

-- Rule: a new sweep role on a transaction settles its landing.
-- Mechanism: kept total: AFTER INSERT statement trigger running settle_landings_of_roles.
-- Without it: a sweep's landing would keep waiting after its transaction got its role.
CREATE OR REPLACE TRIGGER ledger_chain_transaction_roles_settle_landings AFTER INSERT ON public.ledger_chain_transaction_roles REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.settle_landings_of_roles();
COMMENT ON TRIGGER ledger_chain_transaction_roles_settle_landings ON public.ledger_chain_transaction_roles IS
    'Rule: a new sweep role on a transaction settles its landing. Mechanism: kept total: AFTER INSERT statement '
    'trigger running settle_landings_of_roles. Without it: a sweep''s landing would keep waiting after its '
    'transaction got its role.';
