-- Rule: answers whether a scanner's lag is below its network's required confirmations, one block where no policy is
--   set.
-- Mechanism: read only: a helper the spend admission calls.
-- Without it: a payout could be admitted while the scanner is further behind than a reorg can reach.
CREATE OR REPLACE FUNCTION public.scanner_lag_within_confirmations(checked_blockchain_id uuid, checked_lag bigint) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT checked_lag < COALESCE((
        SELECT policy.required_confirmation_count
          FROM public.confirmation_policy_heads AS head
          JOIN public.confirmation_policies AS policy
            ON policy.id = head.policy_id
           AND policy.version = head.policy_version
           AND policy.blockchain_id = head.blockchain_id
         WHERE head.blockchain_id = checked_blockchain_id
    ), 1)
$$;

COMMENT ON FUNCTION public.scanner_lag_within_confirmations(checked_blockchain_id uuid, checked_lag bigint) IS
    'Rule: answers whether a scanner''s lag is below its network''s required confirmations, one block where no '
    'policy is set. Mechanism: read only: a helper the spend admission calls. Without it: a payout could be '
    'admitted while the scanner is further behind than a reorg can reach.';

REVOKE ALL ON FUNCTION public.scanner_lag_within_confirmations(checked_blockchain_id uuid, checked_lag bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION public.scanner_lag_within_confirmations(checked_blockchain_id uuid, checked_lag bigint) TO fiatless_runtime;
