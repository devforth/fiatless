BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- The cutover: from this version the payout lanes sweep, and the old sweep engine is no longer composed. A leg it left
-- live would be orphaned with its signed bytes, its nonce or its fee hold, so the upgrade refuses until it has drained
-- (docs/runbooks/sweep-cutover.md). Its sessions and unreserved items hold nothing and stay for SWEEP-DROP-SQL. Held
-- in share mode, sessions first as every old sweep writer locks them, so no leg starts between the check and commit.
LOCK TABLE public.evm_sweep_sessions IN SHARE MODE;
LOCK TABLE public.evm_sweep_fee_reservations,
           public.evm_sweep_leg_executions,
           public.evm_sweep_nonce_allocations,
           public.evm_sweep_reconciliation_cases,
           public.evm_sweep_canonical_reorg_cases
    IN SHARE MODE;

DO $drained$
DECLARE
    live text[] := ARRAY[]::text[];
BEGIN
    IF EXISTS (SELECT 1 FROM public.evm_sweep_fee_reservations WHERE status = 'active') THEN
        live := live || 'evm_sweep_fee_reservations: a fee hold is active'::text;
    END IF;
    IF EXISTS (SELECT 1 FROM public.evm_sweep_leg_executions
                WHERE status NOT IN ('settled', 'failed', 'cancelled', 'expired_unsent')) THEN
        live := live || 'evm_sweep_leg_executions: a leg is not terminal'::text;
    END IF;
    IF EXISTS (SELECT 1 FROM public.evm_sweep_nonce_allocations
                WHERE status IN ('allocated', 'signed', 'broadcast', 'reconciliation_required', 'operator_attention')) THEN
        live := live || 'evm_sweep_nonce_allocations: a nonce is live'::text;
    END IF;
    IF EXISTS (SELECT 1 FROM public.evm_sweep_reconciliation_cases WHERE status <> 'resolved') THEN
        live := live || 'evm_sweep_reconciliation_cases: a case is unresolved'::text;
    END IF;
    IF EXISTS (SELECT 1 FROM public.evm_sweep_canonical_reorg_cases WHERE status <> 'resolved') THEN
        live := live || 'evm_sweep_canonical_reorg_cases: a case is unresolved'::text;
    END IF;
    IF cardinality(live) > 0 THEN
        RAISE EXCEPTION 'old_sweeps_not_drained: %', array_to_string(live, '; ')
            USING ERRCODE = '55000',
                  HINT = 'Turn Auto sweep off on every EVM, Tron, Solana and XRPL network, run the drain query in '
                         'docs/runbooks/sweep-cutover.md until it lists nothing, then migrate again.';
    END IF;
END;
$drained$;

COMMIT;
