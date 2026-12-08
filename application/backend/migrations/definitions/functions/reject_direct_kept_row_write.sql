-- Rule: wallet_movements and the landing queues are written only by the statements whose history they keep.
-- Mechanism: reject, unless the write comes from their kept-total triggers. It runs with JIT off
--   (definitions/README.md, Planner settings).
-- Without it: a hand edit could make a kept list disagree with its source rows.
CREATE OR REPLACE FUNCTION public.reject_direct_kept_row_write() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    AS $$
BEGIN
    IF pg_trigger_depth() < 2 THEN
        RAISE EXCEPTION '% is written only by the statements whose history it keeps', TG_TABLE_NAME
            USING ERRCODE = '55000';
    END IF;
    RETURN CASE TG_OP WHEN 'DELETE' THEN OLD ELSE NEW END;
END;
$$;

COMMENT ON FUNCTION public.reject_direct_kept_row_write() IS
    'Rule: wallet_movements and the landing queues are written only by the statements whose history they keep. '
    'Mechanism: reject, unless the write comes from their kept-total triggers. It runs with JIT off '
    '(definitions/README.md, Planner settings). Without it: a hand edit could make a kept list disagree with its '
    'source rows.';

REVOKE ALL ON FUNCTION public.reject_direct_kept_row_write() FROM PUBLIC;
