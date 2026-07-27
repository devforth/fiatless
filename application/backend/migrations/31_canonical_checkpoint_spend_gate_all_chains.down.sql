BEGIN;
-- public first: the restored migration-15 body creates its function with an
-- unqualified name, and with pg_catalog first that would target a schema the
-- migration role cannot write.
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 31 downgrade must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Restores migration 15's EVM-only gate verbatim.
--
-- The downgrade refuses while a non-EVM canonical network exists: dropping back
-- to the EVM-only rule would silently stop gating that network's withdrawals,
-- which is exactly the hole this migration closed.
LOCK TABLE public.withdrawal_reservations IN ACCESS EXCLUSIVE MODE;

-- The refusal keys off a non-EVM canonical *checkpoint* rather than a non-EVM
-- runtime identity. An identity with no checkpoint means no lane is running, so
-- narrowing the gate restores exactly the pre-migration-31 behaviour for that
-- network and regresses nothing. A checkpoint means a lane is live and its
-- withdrawals are being gated right now; silently unguarding those is the
-- outcome this refusal exists to prevent.
DO $$
BEGIN
    IF EXISTS (
        SELECT 1
          FROM public.chain_sync_checkpoints AS checkpoint
         WHERE checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
           AND checkpoint.stream <> 'live:evm:canonical:v1'
    ) THEN
        RAISE EXCEPTION
            'refusing to narrow the spend gate to EVM while a non-EVM canonical checkpoint exists'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TRIGGER withdrawal_reservations_canonical_checkpoint_guard
    ON public.withdrawal_reservations;

CREATE FUNCTION enforce_healthy_evm_checkpoint_for_reservation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    chain_code VARCHAR(100);
    required_revision BIGINT;
    checkpoint_id UUID;
BEGIN
    SELECT chain.code, withdrawal.allowlist_revision
      INTO chain_code, required_revision
      FROM withdrawals AS withdrawal
      JOIN blockchains AS blockchain ON blockchain.id = withdrawal.blockchain_id
      JOIN chains AS chain ON chain.id = blockchain.chain_id
     WHERE withdrawal.id = NEW.withdrawal_id
       AND withdrawal.project_id = NEW.project_id
       AND withdrawal.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'withdrawal reservation has no matching network identity'
            USING ERRCODE = '23503';
    END IF;

    IF chain_code IN ('ethereum', 'bsc') OR
       chain_code ~ '^evm-[1-9][0-9]*$' OR
       EXISTS (
           SELECT 1
             FROM chain_runtime_identities AS runtime
            WHERE runtime.blockchain_id = NEW.blockchain_id
              AND runtime.namespace = 'eip155'
       ) OR
       EXISTS (
           SELECT 1
             FROM chain_sync_checkpoints AS typed_checkpoint
            WHERE typed_checkpoint.blockchain_id = NEW.blockchain_id
              AND typed_checkpoint.stream = 'live:evm:canonical:v1'
       ) THEN
        SELECT checkpoint.id
          INTO checkpoint_id
          FROM chain_sync_checkpoints AS checkpoint
         WHERE checkpoint.blockchain_id = NEW.blockchain_id
           AND checkpoint.stream = 'live:evm:canonical:v1'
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
            RAISE EXCEPTION 'canonical EVM checkpoint is unavailable for withdrawal reservation'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    RETURN NEW;
END;
$$;

CREATE TRIGGER withdrawal_reservations_canonical_checkpoint_guard
BEFORE INSERT ON withdrawal_reservations
FOR EACH ROW EXECUTE FUNCTION enforce_healthy_evm_checkpoint_for_reservation();

COMMENT ON FUNCTION enforce_healthy_evm_checkpoint_for_reservation() IS
    'Fail-closed EVM money admission. Missing, lagging, stale, halted, incomplete, errored, or wrong-revision canonical checkpoints reject new reservations. Clearing halted_at alone never reopens spending.';

DROP FUNCTION public.enforce_healthy_canonical_checkpoint_for_reservation();

COMMENT ON FUNCTION enforce_healthy_evm_checkpoint_for_reservation() IS
    'Fail-closed EVM money admission. Missing, lagging, stale, halted, incomplete, errored, or wrong-revision canonical checkpoints reject new reservations. Clearing halted_at alone never reopens spending.';

COMMIT;
