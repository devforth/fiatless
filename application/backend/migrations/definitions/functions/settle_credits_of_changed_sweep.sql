-- Rule: a confirmed sweep settles the credits its deposit wallet received before it was created; any other sweep
--   change refreshes that wallet's credits.
-- Mechanism: kept total, per row on withdrawals. It runs with JIT and sequential scans off (definitions/README.md,
--   Planner settings).
-- Without it: swept deposits would stay listed as owed and be swept again.
CREATE OR REPLACE FUNCTION public.settle_credits_of_changed_sweep() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    IF NEW.status = 'confirmed' THEN
        DELETE FROM public.unswept_deposit_credits AS credit
         WHERE credit.deposit_wallet_id = NEW.source_wallet_id AND credit.chain_asset_id = NEW.chain_asset_id
           AND credit.confirmed_at < NEW.created_at;
    ELSE
        PERFORM public.refresh_unswept_deposit_pair(NEW.source_wallet_id, NEW.chain_asset_id);
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.settle_credits_of_changed_sweep() IS
    'Rule: a confirmed sweep settles the credits its deposit wallet received before it was created; any other sweep'
    ' change refreshes that wallet''s credits. Mechanism: kept total, per row on withdrawals. It runs with JIT and '
    'sequential scans off (definitions/README.md, Planner settings). Without it: swept deposits would stay listed '
    'as owed and be swept again.';

REVOKE ALL ON FUNCTION public.settle_credits_of_changed_sweep() FROM PUBLIC;

-- Rule: a confirmed sweep settles the credits its deposit wallet received before it was created; any other sweep
--   change refreshes that wallet's credits.
-- Mechanism: kept total: AFTER UPDATE OF status row trigger, when ((((new.kind)::text = 'sweep'::text) AND
--   (((old.status)::text = 'confirmed'::text) IS DISTINCT FROM ((new.status)::text = 'confirmed'::text)))), running
--   settle_credits_of_changed_sweep.
-- Without it: swept deposits would stay listed as owed and be swept again.
CREATE OR REPLACE TRIGGER withdrawals_settle_deposit_credits AFTER UPDATE OF status ON public.withdrawals FOR EACH ROW WHEN ((((new.kind)::text = 'sweep'::text) AND (((old.status)::text = 'confirmed'::text) IS DISTINCT FROM ((new.status)::text = 'confirmed'::text)))) EXECUTE FUNCTION public.settle_credits_of_changed_sweep();
COMMENT ON TRIGGER withdrawals_settle_deposit_credits ON public.withdrawals IS
    'Rule: a confirmed sweep settles the credits its deposit wallet received before it was created; any other sweep'
    ' change refreshes that wallet''s credits. Mechanism: kept total: AFTER UPDATE OF status row trigger, when '
    '((((new.kind)::text = ''sweep''::text) AND (((old.status)::text = ''confirmed''::text) IS DISTINCT FROM '
    '((new.status)::text = ''confirmed''::text)))), running settle_credits_of_changed_sweep. Without it: swept '
    'deposits would stay listed as owed and be swept again.';
