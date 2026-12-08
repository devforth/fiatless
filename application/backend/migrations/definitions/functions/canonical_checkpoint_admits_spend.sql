-- Rule: a network admits a spend only while its one canonical checkpoint is live, has scanned, is not stale, halted
--   or failing, and its scanner lag is within its confirmations.
-- Mechanism: read only: a helper the reservation and payout checks call.
-- Without it: money could leave while the scanner is blind and could not see a reorg or a double spend.
CREATE OR REPLACE FUNCTION public.canonical_checkpoint_admits_spend(checked_blockchain_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT (
            SELECT count(*)
              FROM public.chain_sync_checkpoints AS typed_checkpoint
             WHERE typed_checkpoint.blockchain_id = checked_blockchain_id
               AND typed_checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
        ) = 1 AND EXISTS (
            SELECT 1
              FROM public.chain_sync_checkpoints AS checkpoint
             WHERE checkpoint.blockchain_id = checked_blockchain_id
               AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
               AND checkpoint.version > 0
               AND checkpoint.next_position > 0
               AND checkpoint.last_block_id IS NOT NULL
               AND checkpoint.last_block_hash IS NOT NULL
               AND btrim(checkpoint.last_block_hash) <> ''
               AND checkpoint.node_heads_observed_at IS NOT NULL
               AND checkpoint.last_successful_scan_at IS NOT NULL
               AND checkpoint.scanner_stale IS FALSE
               AND public.scanner_lag_within_confirmations(checkpoint.blockchain_id, checkpoint.scanner_lag)
               AND checkpoint.halted_at IS NULL
               AND checkpoint.halt_reason IS NULL
               AND checkpoint.last_error IS NULL)
$$;

COMMENT ON FUNCTION public.canonical_checkpoint_admits_spend(checked_blockchain_id uuid) IS
    'Rule: a network admits a spend only while its one canonical checkpoint is live, has scanned, is not stale, '
    'halted or failing, and its scanner lag is within its confirmations. Mechanism: read only: a helper the '
    'reservation and payout checks call. Without it: money could leave while the scanner is blind and could not see'
    ' a reorg or a double spend.';

REVOKE ALL ON FUNCTION public.canonical_checkpoint_admits_spend(checked_blockchain_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.canonical_checkpoint_admits_spend(checked_blockchain_id uuid) TO fiatless_runtime;
