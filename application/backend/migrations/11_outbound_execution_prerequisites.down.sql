BEGIN;

-- Refuse a downgrade that would silently discard v11-only durable evidence.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM chain_transactions WHERE succeeded IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot downgrade migration 11 with known receipt outcomes'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (
        SELECT 1
          FROM project_chain_transaction_roles role_link
         WHERE NOT EXISTS (
             SELECT 1
               FROM project_chain_transactions compatibility
              WHERE compatibility.project_id = role_link.project_id
                AND compatibility.chain_transaction_id = role_link.chain_transaction_id
                AND compatibility.blockchain_id = role_link.blockchain_id
                AND compatibility.source = role_link.role
         )
    ) THEN
        RAISE EXCEPTION 'cannot downgrade migration 11 with multi-role-only project visibility'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (
        SELECT 1
          FROM project_asset_postings
         WHERE source_type = 'withdrawal_settlement'
           AND role = 'network_fee'
    ) THEN
        RAISE EXCEPTION 'cannot downgrade migration 11 with native network-fee settlement postings'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (
        SELECT 1
          FROM outbound_broadcast_attempts
         WHERE reconciliation_case_id IS NOT NULL OR
               reconciliation_fencing_token IS NOT NULL
    ) THEN
        RAISE EXCEPTION 'cannot downgrade migration 11 with reconciliation-owned broadcast attempts'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP INDEX IF EXISTS uq_evm_nonce_allocations_one_nonterminal_per_state;

DROP TRIGGER IF EXISTS outbound_broadcast_attempts_identity_guard ON outbound_broadcast_attempts;
DROP TRIGGER IF EXISTS outbound_broadcast_attempts_insert_guard ON outbound_broadcast_attempts;
DROP FUNCTION IF EXISTS protect_outbound_broadcast_attempt();
DROP FUNCTION IF EXISTS validate_new_outbound_broadcast_attempt();

DROP INDEX IF EXISTS idx_outbound_broadcast_attempts_reconciliation;
ALTER TABLE outbound_broadcast_attempts
    DROP CONSTRAINT IF EXISTS fk_outbound_broadcast_attempts_reconciliation,
    DROP CONSTRAINT IF EXISTS ck_outbound_broadcast_attempts_reconciliation_owner;
ALTER TABLE outbound_reconciliation_cases
    DROP CONSTRAINT IF EXISTS uq_outbound_reconciliation_attempt_owner;
ALTER TABLE outbound_broadcast_attempts
    DROP COLUMN IF EXISTS reconciliation_fencing_token,
    DROP COLUMN IF EXISTS reconciliation_case_id;

CREATE FUNCTION validate_new_outbound_broadcast_attempt()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    current_status VARCHAR(16);
    current_fence BIGINT;
    current_owner VARCHAR(255);
BEGIN
    SELECT status, lease_fencing_token, lease_owner
      INTO current_status, current_fence, current_owner
      FROM withdrawals
     WHERE id = NEW.withdrawal_id
       AND blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR current_status <> 'signing' OR
       current_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
       current_owner IS DISTINCT FROM NEW.worker_id THEN
        RAISE EXCEPTION 'broadcast attempt was created by a stale or non-signing worker'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER outbound_broadcast_attempts_insert_guard
BEFORE INSERT ON outbound_broadcast_attempts
FOR EACH ROW EXECUTE FUNCTION validate_new_outbound_broadcast_attempt();

CREATE FUNCTION protect_outbound_broadcast_attempt()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'outbound broadcast attempts cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.attempt_number IS DISTINCT FROM OLD.attempt_number OR
       NEW.attempt_token IS DISTINCT FROM OLD.attempt_token OR
       NEW.withdrawal_fencing_token IS DISTINCT FROM OLD.withdrawal_fencing_token OR
       NEW.provider IS DISTINCT FROM OLD.provider OR
       NEW.worker_id IS DISTINCT FROM OLD.worker_id OR
       NEW.started_at IS DISTINCT FROM OLD.started_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbound broadcast attempt identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status <> 'started' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal outbound broadcast attempts are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'started' AND NEW.status IN ('accepted', 'rejected', 'ambiguous')
    ) THEN
        RAISE EXCEPTION 'invalid outbound broadcast attempt status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER outbound_broadcast_attempts_identity_guard
BEFORE UPDATE OR DELETE ON outbound_broadcast_attempts
FOR EACH ROW EXECUTE FUNCTION protect_outbound_broadcast_attempt();

ALTER TABLE project_asset_postings
    DROP CONSTRAINT fk_project_asset_postings_withdrawal,
    DROP CONSTRAINT ck_project_asset_postings_source;

ALTER TABLE project_asset_postings
    ADD CONSTRAINT fk_project_asset_postings_withdrawal
        FOREIGN KEY (withdrawal_id, project_id, blockchain_id, chain_asset_id)
        REFERENCES withdrawals(id, project_id, blockchain_id, chain_asset_id)
        MATCH SIMPLE
        ON DELETE RESTRICT,
    ADD CONSTRAINT ck_project_asset_postings_source CHECK (
        (
            source_type = 'chain_effect' AND chain_effect_id IS NOT NULL AND
            withdrawal_id IS NULL AND audit_event_id IS NULL AND reverses_posting_id IS NULL AND
            role IN ('chain_effect', 'network_fee', 'rent', 'issuer_fee')
        ) OR (
            source_type = 'withdrawal_settlement' AND chain_effect_id IS NULL AND
            withdrawal_id IS NOT NULL AND audit_event_id IS NULL AND reverses_posting_id IS NULL AND
            role = 'principal'
        ) OR (
            source_type = 'operator_adjustment' AND chain_effect_id IS NULL AND
            withdrawal_id IS NULL AND audit_event_id IS NOT NULL AND reverses_posting_id IS NULL AND
            role = 'adjustment'
        ) OR (
            source_type = 'reversal' AND chain_effect_id IS NULL AND
            withdrawal_id IS NULL AND audit_event_id IS NOT NULL AND reverses_posting_id IS NOT NULL AND
            role = 'reversal'
        )
    );

CREATE OR REPLACE FUNCTION validate_project_asset_posting_reference()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    referenced_amount NUMERIC;
    referenced_direction VARCHAR(8);
    referenced_project UUID;
BEGIN
    CASE NEW.source_type
    WHEN 'chain_effect' THEN
        SELECT effect.amount,
               CASE WHEN effect.amount > 0 THEN 'credit' ELSE 'debit' END
          INTO referenced_amount, referenced_direction
          FROM chain_effects effect
          JOIN chain_events event
            ON event.id = effect.event_id
           AND event.blockchain_id = effect.blockchain_id
         WHERE effect.id = NEW.chain_effect_id
           AND effect.blockchain_id = NEW.blockchain_id
           AND effect.chain_asset_id = NEW.chain_asset_id
           AND event.status = 'canonical'
           AND event.finality IN ('confirmed', 'finalized');
        IF NOT FOUND OR abs(referenced_amount) IS DISTINCT FROM NEW.amount OR
           referenced_direction IS DISTINCT FROM NEW.direction THEN
            RAISE EXCEPTION 'chain-effect posting must match one canonical confirmed exact effect'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'withdrawal_settlement' THEN
        SELECT withdrawal.amount
          INTO referenced_amount
          FROM withdrawals withdrawal
         WHERE withdrawal.id = NEW.withdrawal_id
           AND withdrawal.project_id = NEW.project_id
           AND withdrawal.blockchain_id = NEW.blockchain_id
           AND withdrawal.chain_asset_id = NEW.chain_asset_id
           AND withdrawal.status = 'confirmed';
        IF NOT FOUND OR referenced_amount IS DISTINCT FROM NEW.amount OR NEW.direction <> 'debit' THEN
            RAISE EXCEPTION 'withdrawal settlement posting must match one confirmed withdrawal debit exactly'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'operator_adjustment' THEN
        SELECT audit.project_id
          INTO referenced_project
          FROM audit_events audit
         WHERE audit.id = NEW.audit_event_id;
        IF NOT FOUND OR referenced_project IS DISTINCT FROM NEW.project_id THEN
            RAISE EXCEPTION 'operator adjustment requires a project-scoped audit event'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'reversal' THEN
        SELECT original.amount,
               CASE WHEN original.direction = 'credit' THEN 'debit' ELSE 'credit' END
          INTO referenced_amount, referenced_direction
          FROM project_asset_postings original
         WHERE original.id = NEW.reverses_posting_id
           AND original.project_asset_account_id = NEW.project_asset_account_id;
        SELECT audit.project_id
          INTO referenced_project
          FROM audit_events audit
         WHERE audit.id = NEW.audit_event_id;
        IF referenced_amount IS NULL OR referenced_amount IS DISTINCT FROM NEW.amount OR
           referenced_direction IS DISTINCT FROM NEW.direction OR
           referenced_project IS DISTINCT FROM NEW.project_id THEN
            RAISE EXCEPTION 'reversal must exactly invert one posting and have project-scoped audit provenance'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported project asset posting source %', NEW.source_type
            USING ERRCODE = '23514';
    END CASE;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION protect_withdrawal_reservation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    posting_account UUID;
    posting_withdrawal UUID;
    posting_amount NUMERIC;
    posting_direction VARCHAR(8);
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'withdrawal reservations cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.project_asset_account_id IS DISTINCT FROM OLD.project_asset_account_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.purpose IS DISTINCT FROM OLD.purpose OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.withdrawal_fencing_token IS DISTINCT FROM OLD.withdrawal_fencing_token OR
       NEW.reservation_token IS DISTINCT FROM OLD.reservation_token OR
       NEW.reserved_by IS DISTINCT FROM OLD.reserved_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'withdrawal reservation identity and amount are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('consumed', 'released') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal withdrawal reservations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'active' AND NEW.status IN ('consumed', 'released')
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal reservation status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'consumed' THEN
        SELECT project_asset_account_id, withdrawal_id, amount, direction
          INTO posting_account, posting_withdrawal, posting_amount, posting_direction
          FROM project_asset_postings
         WHERE id = NEW.settlement_posting_id;
        IF NOT FOUND OR posting_account IS DISTINCT FROM NEW.project_asset_account_id OR
           posting_direction <> 'debit' OR posting_amount > NEW.amount OR
           (NEW.purpose = 'principal' AND (
               posting_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
               posting_amount IS DISTINCT FROM NEW.amount
           )) THEN
            RAISE EXCEPTION 'reservation consumption must reference a matching exact debit posting'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION validate_withdrawal_confirmation_project_link()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    linked_hash TEXT;
BEGIN
    IF NEW.status NOT IN ('confirming', 'confirmed') THEN
        RETURN NEW;
    END IF;

    SELECT transaction.tx_hash
      INTO linked_hash
      FROM chain_transactions transaction
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id;

    IF NOT FOUND OR linked_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'withdrawal transaction hash differs from linked chain transaction'
            USING ERRCODE = '23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM project_chain_transactions visibility
         WHERE visibility.project_id = NEW.project_id
           AND visibility.chain_transaction_id = NEW.chain_transaction_id
           AND visibility.blockchain_id = NEW.blockchain_id
           AND visibility.source = 'withdrawal'
    ) THEN
        RAISE EXCEPTION 'withdrawal transaction is not visible to its project'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS project_chain_transaction_roles_compatibility_mirror ON project_chain_transaction_roles;
DROP FUNCTION IF EXISTS mirror_project_chain_transaction_compatibility();
DROP TRIGGER IF EXISTS project_chain_transactions_role_mirror ON project_chain_transactions;
DROP FUNCTION IF EXISTS mirror_project_chain_transaction_role();
DROP TRIGGER IF EXISTS project_chain_transaction_roles_immutable ON project_chain_transaction_roles;
DROP TABLE IF EXISTS project_chain_transaction_roles;

DROP TRIGGER IF EXISTS chain_transactions_receipt_outcome_guard ON chain_transactions;
DROP FUNCTION IF EXISTS protect_chain_transaction_receipt_outcome();
ALTER TABLE chain_transactions DROP COLUMN IF EXISTS succeeded;

COMMIT;
