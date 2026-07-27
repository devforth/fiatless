BEGIN;

-- Removing this trigger while EVM money movement is enabled would silently
-- reopen the exact path this migration fences. An approved rollback must first
-- disable every EVM withdrawal capability and drain/resolve all nonterminal
-- work; schema downgrade is not the recovery mechanism for a halted scanner.
-- These locks wait for in-flight writers, then prevent capability, admission,
-- and nonterminal-work state from changing between the drain checks and the
-- trigger drop. The reservation table is locked at the mode DROP TRIGGER will
-- require up front, avoiding a later lock-upgrade TOCTOU window.
LOCK TABLE chains, blockchains, chain_runtime_identities, chain_sync_checkpoints,
    chain_asset_states, withdrawals, outbound_reconciliation_cases,
    outbound_canonical_reorg_cases IN SHARE ROW EXCLUSIVE MODE;
LOCK TABLE withdrawal_reservations IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1
          FROM chain_asset_states AS state
          JOIN blockchains AS blockchain ON blockchain.id = state.blockchain_id
          JOIN chains AS chain ON chain.id = blockchain.chain_id
         WHERE state.withdraw_enabled
           AND (
               chain.code IN ('ethereum', 'bsc') OR
               chain.code ~ '^evm-[1-9][0-9]*$' OR
               EXISTS (
                   SELECT 1 FROM chain_runtime_identities AS runtime
                    WHERE runtime.blockchain_id = blockchain.id
                      AND runtime.namespace = 'eip155'
               ) OR
               EXISTS (
                   SELECT 1 FROM chain_sync_checkpoints AS checkpoint
                    WHERE checkpoint.blockchain_id = blockchain.id
                      AND checkpoint.stream = 'live:evm:canonical:v1'
               )
           )
    ) OR EXISTS (
        SELECT 1
          FROM withdrawals AS withdrawal
          JOIN blockchains AS blockchain ON blockchain.id = withdrawal.blockchain_id
          JOIN chains AS chain ON chain.id = blockchain.chain_id
         WHERE withdrawal.status NOT IN ('confirmed', 'failed', 'cancelled')
           AND (
               chain.code IN ('ethereum', 'bsc') OR
               chain.code ~ '^evm-[1-9][0-9]*$' OR
               EXISTS (
                   SELECT 1 FROM chain_runtime_identities AS runtime
                    WHERE runtime.blockchain_id = blockchain.id
                      AND runtime.namespace = 'eip155'
               ) OR
               EXISTS (
                   SELECT 1 FROM chain_sync_checkpoints AS checkpoint
                    WHERE checkpoint.blockchain_id = blockchain.id
                      AND checkpoint.stream = 'live:evm:canonical:v1'
               )
           )
    ) OR EXISTS (
        SELECT 1
          FROM withdrawal_reservations AS reservation
         WHERE reservation.status = 'active'
           AND EXISTS (
               SELECT 1 FROM chain_sync_checkpoints AS checkpoint
                WHERE checkpoint.blockchain_id = reservation.blockchain_id
                  AND checkpoint.stream = 'live:evm:canonical:v1'
           )
    ) OR EXISTS (
        SELECT 1
          FROM outbound_reconciliation_cases AS reconciliation
          JOIN signed_transaction_intents AS intent
            ON intent.id = reconciliation.signed_transaction_intent_id
           AND intent.withdrawal_id = reconciliation.withdrawal_id
           AND intent.blockchain_id = reconciliation.blockchain_id
         WHERE intent.protocol = 'evm'
           AND reconciliation.status NOT IN ('resolved', 'cancelled')
    ) OR EXISTS (
        SELECT 1 FROM outbound_canonical_reorg_cases
         WHERE status <> 'resolved'
    ) THEN
        RAISE EXCEPTION 'cannot remove canonical EVM spend gate while outbound capability or nonterminal work exists'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TRIGGER IF EXISTS withdrawal_reservations_canonical_checkpoint_guard
    ON withdrawal_reservations;
DROP FUNCTION IF EXISTS enforce_healthy_evm_checkpoint_for_reservation();

-- Restore migration 8's original monotonic attempt-budget guard after the
-- no-send deferral feature is removed.
CREATE OR REPLACE FUNCTION protect_outbound_reconciliation_case()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    audit_project UUID;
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
    IF NOT (OLD.status IN ('pending', 'retry') AND NEW.status = 'running') AND
       NEW.attempt_count IS DISTINCT FROM OLD.attempt_count THEN
        RAISE EXCEPTION 'reconciliation attempt count may change only on a fenced claim'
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
        SELECT audit.project_id INTO audit_project
          FROM audit_events audit WHERE audit.id = NEW.resolution_audit_event_id;
        IF NOT FOUND OR audit_project IS DISTINCT FROM NEW.project_id THEN
            RAISE EXCEPTION 'reconciliation audit event must belong to the project'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    IF OLD.status = 'operator_attention' AND NEW.status IN ('resolved', 'cancelled') AND
       NEW.resolution_audit_event_id IS NULL THEN
        RAISE EXCEPTION 'operator reconciliation resolution requires an audit event'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMIT;
