-- Rule: answers whether a worker still holds a payout's signing claim: the payout is signing under its fence and name,
--   and the lease has not ended.
-- Mechanism: row lock on the payout, and only then the comparison, by the wall clock.
-- Without it: a worker that lost its lease could hold money, take a nonce, sign or send beside the new one.
CREATE OR REPLACE FUNCTION public.withdrawal_lease_is_live(p_withdrawal_id uuid, p_blockchain_id uuid, p_fence bigint, p_worker text) RETURNS boolean
    LANGUAGE plpgsql VOLATILE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    payout record;
BEGIN
    SELECT status, lease_fencing_token, lease_owner, lease_expires_at
      INTO payout
      FROM public.withdrawals
     WHERE id = p_withdrawal_id
       AND blockchain_id = p_blockchain_id
     FOR UPDATE;
    -- After the lock: a lease can end while it waits. FALSE for no such payout: IF NOT NULL would refuse nothing.
    RETURN COALESCE(payout.status = 'signing' AND payout.lease_fencing_token = p_fence AND
                    payout.lease_owner = p_worker AND payout.lease_expires_at > clock_timestamp(), FALSE);
END;
$$;

COMMENT ON FUNCTION public.withdrawal_lease_is_live(p_withdrawal_id uuid, p_blockchain_id uuid, p_fence bigint, p_worker text) IS
    'Rule: answers whether a worker still holds a payout''s signing claim: the payout is signing under its fence and '
    'name, and the lease has not ended. Mechanism: row lock on the payout, and only then the comparison, by the wall '
    'clock. Without it: a worker that lost its lease could hold money, take a nonce, sign or send beside the new one.';

REVOKE ALL ON FUNCTION public.withdrawal_lease_is_live(p_withdrawal_id uuid, p_blockchain_id uuid, p_fence bigint, p_worker text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.withdrawal_lease_is_live(p_withdrawal_id uuid, p_blockchain_id uuid, p_fence bigint, p_worker text) TO fiatless_runtime;
