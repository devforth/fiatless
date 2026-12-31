-- Rule: the highest block at which a nonce proof counts: confirmed, and below the reorg depth the scanner follows. A
--   held payment's failed send ends only at or below it too.
-- Mechanism: read only: a helper the nonce proofs and the EVM settlement call.
-- Without it: a payout could be replaced on a proof a reorg can still undo, or a shop asked again about a send that
--   one reorg of that depth can still make pay.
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

GRANT ALL ON FUNCTION public.evm_nonce_proof_position(checked_blockchain_id uuid, followed_reorg_depth bigint) TO fiatless_runtime;
