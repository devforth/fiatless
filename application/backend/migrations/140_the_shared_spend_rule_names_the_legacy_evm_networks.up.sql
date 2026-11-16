BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- The networks provisioned before runtime identities existed, known by their EVM chain code: one family's rule, which
-- the shared spend rule calls by name.
CREATE FUNCTION public.evm_network_predates_identities(checked_blockchain_id uuid)
    RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
        SELECT 1
          FROM public.blockchains AS blockchain
          JOIN public.chains AS chain ON chain.id = blockchain.chain_id
         WHERE blockchain.id = checked_blockchain_id
           AND (chain.code IN ('ethereum', 'bsc') OR chain.code ~ '^evm-[1-9][0-9]*$'))
$$;

GRANT EXECUTE ON FUNCTION public.evm_network_predates_identities(uuid) TO fiatless_runtime;

-- Version 130's rule, clause for clause, with its EVM arm by name.
CREATE OR REPLACE FUNCTION public.canonical_checkpoint_admits_spend(checked_blockchain_id uuid, required_revision bigint)
    RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT CASE
        WHEN public.evm_network_predates_identities(checked_blockchain_id)
          OR EXISTS (
                 SELECT 1
                   FROM public.chain_runtime_identities AS runtime
                  WHERE runtime.blockchain_id = checked_blockchain_id)
          OR EXISTS (
                 SELECT 1
                   FROM public.chain_sync_checkpoints AS typed_checkpoint
                  WHERE typed_checkpoint.blockchain_id = checked_blockchain_id
                    AND typed_checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$')
        THEN (
            SELECT count(*)
              FROM public.chain_sync_checkpoints AS typed_checkpoint
             WHERE typed_checkpoint.blockchain_id = checked_blockchain_id
               AND typed_checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
        ) = 1 AND EXISTS (
            SELECT 1
              FROM public.chain_sync_checkpoints AS checkpoint
             WHERE checkpoint.blockchain_id = checked_blockchain_id
               AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
               AND checkpoint.allowlist_revision >= required_revision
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
        ELSE true
    END
$$;

COMMIT;
