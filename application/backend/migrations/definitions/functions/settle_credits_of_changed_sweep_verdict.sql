-- Rule: a zero-balance or below-threshold sweep verdict settles the credits before it; a verdict that changes or
--   goes refreshes them.
-- Mechanism: kept total, per row on sweep_verdicts. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: the planner would keep offering credits it already judged not worth sweeping, or forget ones it
--   should.
CREATE OR REPLACE FUNCTION public.settle_credits_of_changed_sweep_verdict() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF OLD.verdict IN ('zero_balance', 'below_threshold') THEN
            PERFORM public.refresh_unswept_deposit_pair(OLD.deposit_wallet_id, OLD.chain_asset_id);
        END IF;
        RETURN NULL;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.verdict IN ('zero_balance', 'below_threshold') AND (
           NEW.verdict NOT IN ('zero_balance', 'below_threshold') OR
           (OLD.deposit_wallet_id, OLD.chain_asset_id) IS DISTINCT FROM (NEW.deposit_wallet_id, NEW.chain_asset_id)) THEN
        PERFORM public.refresh_unswept_deposit_pair(OLD.deposit_wallet_id, OLD.chain_asset_id);
    END IF;
    IF NEW.verdict IN ('zero_balance', 'below_threshold') THEN
        DELETE FROM public.unswept_deposit_credits AS credit
         WHERE credit.deposit_wallet_id = NEW.deposit_wallet_id AND credit.chain_asset_id = NEW.chain_asset_id
           AND credit.confirmed_at < NEW.decided_at;
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.settle_credits_of_changed_sweep_verdict() IS
    'Rule: a zero-balance or below-threshold sweep verdict settles the credits before it; a verdict that changes or'
    ' goes refreshes them. Mechanism: kept total, per row on sweep_verdicts. It runs with JIT and sequential scans '
    'off (definitions/README.md, Planner settings). Without it: the planner would keep offering credits it already '
    'judged not worth sweeping, or forget ones it should.';

REVOKE ALL ON FUNCTION public.settle_credits_of_changed_sweep_verdict() FROM PUBLIC;

-- Rule: a zero-balance or below-threshold sweep verdict settles the credits before it; a verdict that changes or
--   goes refreshes them.
-- Mechanism: kept total: AFTER INSERT or DELETE or UPDATE row trigger running
--   settle_credits_of_changed_sweep_verdict.
-- Without it: the planner would keep offering credits it already judged not worth sweeping, or forget ones it
--   should.
CREATE OR REPLACE TRIGGER sweep_verdicts_settle_deposit_credits AFTER INSERT OR DELETE OR UPDATE ON public.sweep_verdicts FOR EACH ROW EXECUTE FUNCTION public.settle_credits_of_changed_sweep_verdict();
COMMENT ON TRIGGER sweep_verdicts_settle_deposit_credits ON public.sweep_verdicts IS
    'Rule: a zero-balance or below-threshold sweep verdict settles the credits before it; a verdict that changes or'
    ' goes refreshes them. Mechanism: kept total: AFTER INSERT or DELETE or UPDATE row trigger running '
    'settle_credits_of_changed_sweep_verdict. Without it: the planner would keep offering credits it already judged'
    ' not worth sweeping, or forget ones it should.';
