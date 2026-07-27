BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 31 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Migration 31 — the withdrawal spend gate learns every canonical chain.
--
-- Migration 15 made a withdrawal reservation conditional on a healthy canonical
-- checkpoint, but recognised only 'live:evm:canonical:v1' and only EVM-shaped
-- networks. That was correct while EVM was the sole canonical runtime. It is
-- not correct with a second one: a Tron reservation would have been admitted
-- with no checkpoint check at all — no staleness, lag, halt, error or
-- allowlist-revision gate — which is precisely the admission that migration 15
-- exists to prevent.
--
-- The rule is now chain-neutral and fail-closed:
--
--   A network is canonical once it has an immutable runtime identity, which
--   provisioning writes before any scanner can start. A canonical network must
--   have exactly one canonical live checkpoint and that checkpoint must be
--   healthy, or the reservation is refused.
--
-- Networks with no canonical runtime keep their previous behaviour. That is
-- deliberate rather than an oversight: Bitcoin, Solana and XRPL have no
-- checkpoint to be healthy yet, and refusing their withdrawals here would break
-- working chains to guard a risk they do not carry. Each gains the gate the
-- moment it gains a runtime identity.

CREATE FUNCTION public.enforce_healthy_canonical_checkpoint_for_reservation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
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
       AND withdrawal.project_id = NEW.project_id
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
           AND checkpoint.allowlist_revision = required_revision
           AND checkpoint.version > 0
           AND checkpoint.next_position > 0
           AND checkpoint.last_block_id IS NOT NULL
           AND checkpoint.last_block_hash IS NOT NULL
           AND btrim(checkpoint.last_block_hash) <> ''
           AND checkpoint.node_heads_observed_at IS NOT NULL
           AND checkpoint.last_successful_scan_at IS NOT NULL
           AND checkpoint.scanner_stale IS FALSE
           AND checkpoint.scanner_lag = 0
           AND checkpoint.halted_at IS NULL
           AND checkpoint.halt_reason IS NULL
           AND checkpoint.last_error IS NULL
         FOR SHARE;
        IF NOT FOUND OR checkpoint_id IS NULL THEN
            RAISE EXCEPTION
                'canonical checkpoint is unavailable for withdrawal reservation'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    RETURN NEW;
END;
$$;

DROP TRIGGER withdrawal_reservations_canonical_checkpoint_guard
    ON public.withdrawal_reservations;
CREATE TRIGGER withdrawal_reservations_canonical_checkpoint_guard
BEFORE INSERT ON public.withdrawal_reservations
FOR EACH ROW
EXECUTE FUNCTION public.enforce_healthy_canonical_checkpoint_for_reservation();

DROP FUNCTION public.enforce_healthy_evm_checkpoint_for_reservation();

COMMENT ON FUNCTION public.enforce_healthy_canonical_checkpoint_for_reservation() IS
    'Fail-closed money admission for every canonical chain. Missing, ambiguous, lagging, stale, halted, incomplete, errored, or wrong-revision canonical checkpoints reject new reservations. Clearing halted_at alone never reopens spending.';

COMMIT;
