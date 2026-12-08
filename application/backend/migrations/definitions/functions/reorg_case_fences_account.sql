-- Rule: answers whether an unresolved reorg case fences a ledger account.
-- Mechanism: read only: a helper the reservation checks call.
-- Without it: an account a reorg is still compensating could be spent from.
CREATE OR REPLACE FUNCTION public.reorg_case_fences_account(checked_account_id uuid) RETURNS boolean
    LANGUAGE sql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
        SELECT 1
          FROM public.outbound_canonical_reorg_account_fences AS fence
          JOIN public.outbound_canonical_reorg_cases AS owner ON owner.id = fence.case_id
         WHERE fence.ledger_account_id = checked_account_id
           AND owner.status <> 'resolved'
    )
$$;

COMMENT ON FUNCTION public.reorg_case_fences_account(checked_account_id uuid) IS
    'Rule: answers whether an unresolved reorg case fences a ledger account. Mechanism: read only: a helper the '
    'reservation checks call. Without it: an account a reorg is still compensating could be spent from.';

REVOKE ALL ON FUNCTION public.reorg_case_fences_account(checked_account_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.reorg_case_fences_account(checked_account_id uuid) TO fiatless_runtime;
