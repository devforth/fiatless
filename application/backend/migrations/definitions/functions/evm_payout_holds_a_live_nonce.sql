-- Rule: answers whether an EVM payout still holds a nonce lane.
-- Mechanism: read only: a helper over active_evm_nonce_lanes.
-- Without it: a payout whose nonce is live could be failed while its bytes can still land.
CREATE OR REPLACE FUNCTION public.evm_payout_holds_a_live_nonce(checked_withdrawal_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
        SELECT 1
          FROM public.active_evm_nonce_lanes AS lane
         WHERE lane.owner_kind = 'withdrawal'
           AND lane.owner_id = checked_withdrawal_id);
$$;

COMMENT ON FUNCTION public.evm_payout_holds_a_live_nonce(checked_withdrawal_id uuid) IS
    'Rule: answers whether an EVM payout still holds a nonce lane. Mechanism: read only: a helper over '
    'active_evm_nonce_lanes. Without it: a payout whose nonce is live could be failed while its bytes can still '
    'land.';

REVOKE ALL ON FUNCTION public.evm_payout_holds_a_live_nonce(checked_withdrawal_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.evm_payout_holds_a_live_nonce(checked_withdrawal_id uuid) TO fiatless_runtime;
