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

-- Under the network's count of confirmations the scanner has seen every block its policy calls confirmed.
-- Only a count policy has one: any other, or none active, still needs lag 0. A NULL lag is never accepted.
CREATE FUNCTION public.scanner_lag_within_confirmations(checked_blockchain_id uuid, checked_lag bigint)
    RETURNS boolean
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
           AND head.activated_at <= clock_timestamp()
           AND policy.activated_at <= clock_timestamp()
    ), 1)
$$;

GRANT EXECUTE ON FUNCTION public.scanner_lag_within_confirmations(uuid, bigint) TO fiatless_runtime;

-- That lag, and a key-share lock: a reservation never waits behind the scanner committing its next block.
CREATE OR REPLACE FUNCTION public.enforce_healthy_canonical_checkpoint_for_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $_$
DECLARE
    chain_code VARCHAR(100);
    required_revision BIGINT;
    canonical_network BOOLEAN;
    canonical_streams INTEGER;
    checkpoint_id UUID;
BEGIN
    SELECT chain.code, withdrawal.allowlist_revision
      INTO chain_code, required_revision
      FROM public.withdrawals AS withdrawal
      JOIN public.blockchains AS blockchain ON blockchain.id = withdrawal.blockchain_id
      JOIN public.chains AS chain ON chain.id = blockchain.chain_id
     WHERE withdrawal.id = NEW.withdrawal_id
       AND withdrawal.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'withdrawal reservation has no matching network identity'
            USING ERRCODE = '23503';
    END IF;

    -- An immutable runtime identity is the durable proof that a network is
    -- served by a canonical runtime. The two legacy EVM tests are retained so a
    -- network provisioned before runtime identities existed stays gated, and the
    -- checkpoint test keeps a network gated even if its identity row were ever
    -- absent.
    canonical_network :=
        chain_code IN ('ethereum', 'bsc') OR
        chain_code ~ '^evm-[1-9][0-9]*$' OR
        EXISTS (
            SELECT 1
              FROM public.chain_runtime_identities AS runtime
             WHERE runtime.blockchain_id = NEW.blockchain_id
        ) OR
        EXISTS (
            SELECT 1
              FROM public.chain_sync_checkpoints AS typed_checkpoint
             WHERE typed_checkpoint.blockchain_id = NEW.blockchain_id
               AND typed_checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
        );

    IF canonical_network THEN
        -- Exactly one canonical live lane per network. Zero means the runtime
        -- has not provisioned; more than one means two lanes disagree about the
        -- same chain, and neither may admit a spend.
        SELECT count(*)
          INTO canonical_streams
          FROM public.chain_sync_checkpoints AS typed_checkpoint
         WHERE typed_checkpoint.blockchain_id = NEW.blockchain_id
           AND typed_checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$';
        IF canonical_streams <> 1 THEN
            RAISE EXCEPTION
                'canonical checkpoint is unavailable for withdrawal reservation'
                USING ERRCODE = '55000';
        END IF;

        SELECT checkpoint.id
          INTO checkpoint_id
          FROM public.chain_sync_checkpoints AS checkpoint
         WHERE checkpoint.blockchain_id = NEW.blockchain_id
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
           AND checkpoint.last_error IS NULL
         FOR KEY SHARE;
        IF NOT FOUND OR checkpoint_id IS NULL THEN
            RAISE EXCEPTION
                'canonical checkpoint is unavailable for withdrawal reservation'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    RETURN NEW;
END;
$_$;

COMMENT ON FUNCTION public.enforce_healthy_canonical_checkpoint_for_reservation() IS 'Fail-closed money admission for every canonical chain. Missing, ambiguous, stale, halted, incomplete, errored, or wrong-revision canonical checkpoints, and a scanner as many blocks behind its node as the confirmation count, reject new reservations. Clearing halted_at alone never reopens spending.';

COMMIT;
