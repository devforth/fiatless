BEGIN;

-- A reconciliation claim normally consumes one bounded attempt. When the
-- final database gate proves the node callback was never invoked, the exact
-- rejected/no-send attempt below authorizes returning that budget unit. This
-- is deliberately narrower than a general attempt_count decrement.
CREATE OR REPLACE FUNCTION protect_outbound_reconciliation_case()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    audit_project UUID;
    exact_no_send_deferral BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'outbound reconciliation cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.broadcast_attempt_id IS DISTINCT FROM OLD.broadcast_attempt_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.reason_code IS DISTINCT FROM OLD.reason_code OR
       NEW.max_attempts IS DISTINCT FROM OLD.max_attempts OR
       NEW.created_by IS DISTINCT FROM OLD.created_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbound reconciliation case identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.attention_requested_at IS NOT NULL AND (
       NEW.attention_reason_code IS DISTINCT FROM OLD.attention_reason_code OR
       NEW.attention_requested_at IS DISTINCT FROM OLD.attention_requested_at) THEN
        RAISE EXCEPTION 'operator-attention evidence is immutable once requested'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('resolved', 'cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal outbound reconciliation cases are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status IN ('pending', 'retry') AND NEW.status IN ('running', 'operator_attention', 'cancelled')) OR
        (OLD.status = 'running' AND NEW.status IN ('retry', 'resolved', 'operator_attention', 'cancelled')) OR
        (OLD.status = 'operator_attention' AND NEW.status IN ('resolved', 'cancelled'))
    ) THEN
        RAISE EXCEPTION 'invalid outbound reconciliation status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN ('pending', 'retry') AND NEW.status = 'running' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.last_attempt_at IS NULL THEN
            RAISE EXCEPTION 'reconciliation claim must increment its fence/attempt and record attempt time exactly once'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'reconciliation lease fencing token may change only on claim'
            USING ERRCODE = '23514';
    END IF;

    exact_no_send_deferral := OLD.status = 'running' AND NEW.status = 'retry' AND
        OLD.attempt_count > 0 AND NEW.attempt_count = OLD.attempt_count - 1 AND
        NEW.last_safe_error_code = 'canonical_send_deferred' AND
        NEW.last_error_at IS NOT NULL AND EXISTS (
            SELECT 1
              FROM outbound_broadcast_attempts AS attempt
             WHERE attempt.reconciliation_case_id = OLD.id
               AND attempt.reconciliation_fencing_token = OLD.lease_fencing_token
               AND attempt.signed_transaction_intent_id = OLD.signed_transaction_intent_id
               AND attempt.withdrawal_id = OLD.withdrawal_id
               AND attempt.blockchain_id = OLD.blockchain_id
               AND attempt.status = 'rejected'
               AND attempt.safe_error_code = 'canonical_send_deferred'
               AND attempt.safe_context =
                   '{"exact_persisted_bytes":true,"network_send_attempted":false,"phase":"canonical_send_deferred"}'::jsonb
               AND attempt.completed_at IS NOT NULL
        );
    IF NOT (OLD.status IN ('pending', 'retry') AND NEW.status = 'running') AND
       NEW.attempt_count IS DISTINCT FROM OLD.attempt_count AND
       NOT exact_no_send_deferral THEN
        RAISE EXCEPTION 'reconciliation attempt count may change only on a fenced claim or exact no-send deferral'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'running' AND NEW.status = 'running' AND (
       NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
       NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
       NEW.lease_expires_at < OLD.lease_expires_at) THEN
        RAISE EXCEPTION 'running reconciliation lease ownership is fenced and expiry cannot decrease'
            USING ERRCODE = '40001';
    END IF;
    IF NEW.resolution_audit_event_id IS NOT NULL THEN
        SELECT audit.project_id
          INTO audit_project
          FROM audit_events audit
         WHERE audit.id = NEW.resolution_audit_event_id;
        IF NOT FOUND OR audit_project IS DISTINCT FROM NEW.project_id THEN
            RAISE EXCEPTION 'reconciliation audit event must belong to the project'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    IF OLD.status = 'operator_attention' AND NEW.status IN ('resolved', 'cancelled') THEN
        IF NEW.resolution_audit_event_id IS NULL THEN
            RAISE EXCEPTION 'operator reconciliation resolution requires an audit event'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

-- A claimed worker can reach preparation after the live scanner has detected a
-- fork. The scanner checkpoint is therefore the database-owned admission gate,
-- not merely an application polling signal. FOR SHARE serializes reservation
-- commits against the scanner's stale/halt UPDATE.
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

COMMIT;
