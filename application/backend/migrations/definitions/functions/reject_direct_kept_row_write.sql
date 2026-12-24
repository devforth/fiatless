-- Rule: wallet_movements and wallet_activity are written only by the statements whose history they keep.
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
    'Rule: wallet_movements and wallet_activity are written only by the statements whose history they keep. '
    'Mechanism: reject, unless the write comes from their kept-total triggers. It runs with JIT off '
    '(definitions/README.md, Planner settings). Without it: a hand edit could make a kept list disagree with its '
    'source rows.';

REVOKE ALL ON FUNCTION public.reject_direct_kept_row_write() FROM PUBLIC;

-- Rule: wallet_movements is written only by the statements whose history it keeps.
-- Mechanism: reject: BEFORE INSERT or DELETE or UPDATE row trigger running reject_direct_kept_row_write.
-- Without it: a hand edit could make a kept list disagree with its source rows.
CREATE OR REPLACE TRIGGER wallet_movements_follow_effects BEFORE INSERT OR DELETE OR UPDATE ON public.wallet_movements FOR EACH ROW EXECUTE FUNCTION public.reject_direct_kept_row_write();
COMMENT ON TRIGGER wallet_movements_follow_effects ON public.wallet_movements IS
    'Rule: wallet_movements is written only by the statements whose history it keeps. Mechanism: reject: BEFORE '
    'INSERT or DELETE or UPDATE row trigger running reject_direct_kept_row_write. Without it: a hand edit could '
    'make a kept list disagree with its source rows.';

-- Rule: wallet_activity is written only by the statements whose history it keeps.
-- Mechanism: reject: BEFORE INSERT or DELETE or UPDATE row trigger running reject_direct_kept_row_write.
-- Without it: a hand edit could make a kept list disagree with its source rows.
CREATE OR REPLACE TRIGGER wallet_activity_follow_movements BEFORE INSERT OR DELETE OR UPDATE ON public.wallet_activity FOR EACH ROW EXECUTE FUNCTION public.reject_direct_kept_row_write();
COMMENT ON TRIGGER wallet_activity_follow_movements ON public.wallet_activity IS
    'Rule: wallet_activity is written only by the statements whose history it keeps. Mechanism: reject: BEFORE '
    'INSERT or DELETE or UPDATE row trigger running reject_direct_kept_row_write. Without it: a hand edit could '
    'make a kept list disagree with its source rows.';
