-- Rule: answers whether the gateway's own send at an EVM nonce left it empty: its payout ended, is never sent again, and
--   may still land (ended_payout_may_land), so no transaction holds the nonce.
-- Mechanism: read only: the fill door, its schema check and the view of waiting nonces ask it.
-- Without it: a nonce a reorg emptied under an ended payout could not be filled, and would hold every later payout.
CREATE OR REPLACE FUNCTION public.evm_nonce_left_empty(p_allocation_id uuid) RETURNS boolean
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
        SELECT 1
          FROM public.evm_nonce_allocations AS ours
          JOIN public.withdrawals AS payout ON payout.id = ours.withdrawal_id
         WHERE ours.id = p_allocation_id
           -- The lane sends any other ended one again (evicted_broadcast.go), but a held payment's failed send: that
           -- one is a customer address's, which no fill serves.
           AND (ours.status = 'replaced' OR payout.kind = 'payout' AND payout.status = 'failed')
           AND public.ended_payout_may_land(payout.id))
$$;

REVOKE ALL ON FUNCTION public.evm_nonce_left_empty(p_allocation_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.evm_nonce_left_empty(p_allocation_id uuid) TO fiatless_runtime;
GRANT ALL ON FUNCTION public.evm_nonce_left_empty(p_allocation_id uuid) TO fiatless_admin;
