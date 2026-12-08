-- Rule: the highest block at which a nonce proof counts: confirmed, and below the reorg depth the scanner follows.
-- Mechanism: read only: a helper the nonce proofs call.
-- Without it: a payout could be replaced on a proof a reorg can still undo.
CREATE OR REPLACE FUNCTION public.evm_nonce_proof_position(checked_blockchain_id uuid, followed_reorg_depth bigint) RETURNS bigint
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT LEAST(confirmed.position, checkpoint.next_position - followed_reorg_depth - 1)
      FROM (SELECT public.evm_confirmed_position(checked_blockchain_id) AS position) AS confirmed
      JOIN public.chain_sync_checkpoints AS checkpoint
        ON checkpoint.blockchain_id = checked_blockchain_id
       AND checkpoint.stream = 'live:evm:canonical:v1'
     WHERE confirmed.position IS NOT NULL
       AND followed_reorg_depth IS NOT NULL;
$$;

COMMENT ON FUNCTION public.evm_nonce_proof_position(checked_blockchain_id uuid, followed_reorg_depth bigint) IS
    'Rule: the highest block at which a nonce proof counts: confirmed, and below the reorg depth the scanner '
    'follows. Mechanism: read only: a helper the nonce proofs call. Without it: a payout could be replaced on a '
    'proof a reorg can still undo.';

REVOKE ALL ON FUNCTION public.evm_nonce_proof_position(checked_blockchain_id uuid, followed_reorg_depth bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION public.evm_nonce_proof_position(checked_blockchain_id uuid, followed_reorg_depth bigint) TO fiatless_runtime;
