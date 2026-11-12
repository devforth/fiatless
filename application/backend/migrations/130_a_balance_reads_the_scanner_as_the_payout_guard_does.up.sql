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

-- Version 101's scanner rule, moved out of the reservation guard so the balance reads call the same SQL: a network a
-- canonical runtime serves admits a spend only through exactly one canonical live lane, healthy at the revision (none
-- has not provisioned, two disagree about the chain). A runtime identity proves the runtime; the legacy EVM codes gate a
-- network provisioned before identities existed, the stream test one whose identity row were ever absent.
CREATE FUNCTION public.canonical_checkpoint_admits_spend(checked_blockchain_id uuid, required_revision bigint)
    RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT CASE
        WHEN EXISTS (
                 SELECT 1
                   FROM public.blockchains AS blockchain
                   JOIN public.chains AS chain ON chain.id = blockchain.chain_id
                  WHERE blockchain.id = checked_blockchain_id
                    AND (chain.code IN ('ethereum', 'bsc') OR chain.code ~ '^evm-[1-9][0-9]*$'))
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

GRANT EXECUTE ON FUNCTION public.canonical_checkpoint_admits_spend(uuid, bigint) TO fiatless_runtime;

-- The lanes are locked before the rule reads them: a key-share lock, so a reservation never waits behind the scanner
-- committing its next block, and nothing removes a lane under it.
CREATE OR REPLACE FUNCTION public.enforce_healthy_canonical_checkpoint_for_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $_$
DECLARE
    required_revision BIGINT;
BEGIN
    SELECT withdrawal.allowlist_revision
      INTO required_revision
      FROM public.withdrawals AS withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id
       AND withdrawal.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'withdrawal reservation has no matching network identity'
            USING ERRCODE = '23503';
    END IF;

    PERFORM 1
       FROM public.chain_sync_checkpoints AS checkpoint
      WHERE checkpoint.blockchain_id = NEW.blockchain_id
        AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
      FOR KEY SHARE;
    IF public.canonical_checkpoint_admits_spend(NEW.blockchain_id, required_revision) IS NOT TRUE THEN
        RAISE EXCEPTION
            'canonical checkpoint is unavailable for withdrawal reservation'
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$_$;

COMMIT;
