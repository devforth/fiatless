-- Rule: answers whether the Tron chain's time is strictly past an instant: a canonical block stamped after it, deep
--   enough that no rewind can orphan it.
-- Mechanism: read only: a helper the Tron expiry proofs call.
-- Without it: a Tron transaction could be taken as expired while a later block can still carry it.
CREATE OR REPLACE FUNCTION public.tron_chain_time_has_passed(checked_blockchain_id uuid, checked_instant timestamp with time zone) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
        SELECT 1
          FROM public.chain_sync_checkpoints AS checkpoint
          JOIN public.chain_blocks AS tip
            ON tip.id = checkpoint.last_block_id
           AND tip.blockchain_id = checkpoint.blockchain_id
           AND tip.status = 'canonical'
         CROSS JOIN LATERAL (
             -- The runtime refuses a TRON_CANONICAL_MAX_REORG_DEPTH above 64, so no rewind orphans this block.
             SELECT buried.block_time
               FROM public.chain_blocks AS buried
              WHERE buried.blockchain_id = checkpoint.blockchain_id
                AND buried.status = 'canonical'
                AND buried.position <= tip.position - 64
              ORDER BY buried.position DESC
              LIMIT 1
         ) AS proof
         WHERE checkpoint.blockchain_id = checked_blockchain_id
           AND checkpoint.stream = 'live:tron:canonical:v1'
           AND checkpoint.halted_at IS NULL
           AND checkpoint.scanner_stale IS FALSE
           AND checkpoint.last_error IS NULL
           -- Strictly later: a block stamped at the instant still lets the next one carry the bytes.
           AND proof.block_time > checked_instant
    );
$$;

COMMENT ON FUNCTION public.tron_chain_time_has_passed(checked_blockchain_id uuid, checked_instant timestamp with time zone) IS
    'Rule: answers whether the Tron chain''s time is strictly past an instant: a canonical block stamped after it, '
    'deep enough that no rewind can orphan it. Mechanism: read only: a helper the Tron expiry proofs call. Without '
    'it: a Tron transaction could be taken as expired while a later block can still carry it.';

REVOKE ALL ON FUNCTION public.tron_chain_time_has_passed(checked_blockchain_id uuid, checked_instant timestamp with time zone) FROM PUBLIC;
GRANT ALL ON FUNCTION public.tron_chain_time_has_passed(checked_blockchain_id uuid, checked_instant timestamp with time zone) TO fiatless_runtime;
