-- Rule: an EVM network's confirmed block position: its live canonical checkpoint less the policy's confirmations,
--   while the scanner is neither halted, stale nor failing.
-- Mechanism: read only: a helper the nonce proofs call.
-- Without it: a nonce could be proven taken at a block the chain has not confirmed.
CREATE OR REPLACE FUNCTION public.evm_confirmed_position(checked_blockchain_id uuid) RETURNS bigint
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT checkpoint.next_position - policy.required_confirmation_count
      FROM public.chain_sync_checkpoints AS checkpoint
      JOIN public.confirmation_policy_heads AS head
        ON head.blockchain_id = checkpoint.blockchain_id
      JOIN public.confirmation_policies AS policy
        ON policy.id = head.policy_id
       AND policy.version = head.policy_version
       AND policy.blockchain_id = head.blockchain_id
     WHERE checkpoint.blockchain_id = checked_blockchain_id
       AND checkpoint.stream = 'live:evm:canonical:v1'
       AND checkpoint.halted_at IS NULL
       AND checkpoint.scanner_stale IS FALSE
       AND checkpoint.last_error IS NULL;
$$;

COMMENT ON FUNCTION public.evm_confirmed_position(checked_blockchain_id uuid) IS
    'Rule: an EVM network''s confirmed block position: its live canonical checkpoint less the policy''s '
    'confirmations, while the scanner is neither halted, stale nor failing. Mechanism: read only: a helper the '
    'nonce proofs call. Without it: a nonce could be proven taken at a block the chain has not confirmed.';

REVOKE ALL ON FUNCTION public.evm_confirmed_position(checked_blockchain_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.evm_confirmed_position(checked_blockchain_id uuid) TO fiatless_runtime;
