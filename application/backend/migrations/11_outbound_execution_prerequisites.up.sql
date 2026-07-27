BEGIN;

-- A receipt can prove protocol execution before final confirmation. NULL is
-- unknown/not-applicable; once observed, the outcome cannot be erased or
-- contradicted by a replay from another replica.
ALTER TABLE chain_transactions
    ADD COLUMN succeeded BOOLEAN;

CREATE FUNCTION protect_chain_transaction_receipt_outcome()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.succeeded IS NOT NULL AND
       NEW.succeeded IS DISTINCT FROM OLD.succeeded THEN
        RAISE EXCEPTION 'known chain transaction receipt outcome is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER chain_transactions_receipt_outcome_guard
BEFORE UPDATE OF succeeded ON chain_transactions
FOR EACH ROW EXECUTE FUNCTION protect_chain_transaction_receipt_outcome();

-- The compatibility visibility table can represent only one source role for
-- a project/transaction pair. Keep it intact while introducing a multi-role,
-- append-only projection and mirroring all legacy inserts during migration.
CREATE TABLE project_chain_transaction_roles (
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
    chain_transaction_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    role VARCHAR(16) NOT NULL CHECK (role IN (
        'deposit', 'withdrawal', 'sweep', 'manual'
    )),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (project_id, chain_transaction_id, role),
    CONSTRAINT fk_project_chain_transaction_roles_transaction
        FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES chain_transactions(id, blockchain_id)
        ON DELETE RESTRICT
);

CREATE INDEX idx_project_chain_transaction_roles_listing
    ON project_chain_transaction_roles (
        project_id, created_at DESC, chain_transaction_id DESC, role
    );

INSERT INTO project_chain_transaction_roles (
    project_id, chain_transaction_id, blockchain_id, role, created_at
)
SELECT project_id, chain_transaction_id, blockchain_id, source, created_at
  FROM project_chain_transactions;

CREATE TRIGGER project_chain_transaction_roles_immutable
BEFORE UPDATE OR DELETE ON project_chain_transaction_roles
FOR EACH ROW EXECUTE FUNCTION reject_project_chain_transaction_mutation();

CREATE FUNCTION mirror_project_chain_transaction_role()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    INSERT INTO project_chain_transaction_roles (
        project_id, chain_transaction_id, blockchain_id, role, created_at
    ) VALUES (
        NEW.project_id, NEW.chain_transaction_id, NEW.blockchain_id,
        NEW.source, NEW.created_at
    ) ON CONFLICT (project_id, chain_transaction_id, role) DO NOTHING;
    RETURN NEW;
END;
$$;

CREATE TRIGGER project_chain_transactions_role_mirror
AFTER INSERT ON project_chain_transactions
FOR EACH ROW EXECUTE FUNCTION mirror_project_chain_transaction_role();

CREATE FUNCTION mirror_project_chain_transaction_compatibility()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    INSERT INTO project_chain_transactions (
        project_id, chain_transaction_id, blockchain_id, source, created_at
    ) VALUES (
        NEW.project_id, NEW.chain_transaction_id, NEW.blockchain_id,
        NEW.role, NEW.created_at
    ) ON CONFLICT (project_id, chain_transaction_id) DO NOTHING;
    RETURN NEW;
END;
$$;

CREATE TRIGGER project_chain_transaction_roles_compatibility_mirror
AFTER INSERT ON project_chain_transaction_roles
FOR EACH ROW EXECUTE FUNCTION mirror_project_chain_transaction_compatibility();

-- Confirmation links use the multi-role projection. The compatibility table
-- remains readable during rollout, but its two-column key cannot represent a
-- second role for the same project/transaction pair.
CREATE OR REPLACE FUNCTION validate_withdrawal_confirmation_project_link()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    linked_hash TEXT;
    linked_state VARCHAR(16);
    linked_succeeded BOOLEAN;
    linked_chain_code TEXT;
BEGIN
    IF NEW.status NOT IN ('confirming', 'confirmed') THEN
        RETURN NEW;
    END IF;

    SELECT transaction.tx_hash, transaction.state, transaction.succeeded, chain.code
      INTO linked_hash, linked_state, linked_succeeded, linked_chain_code
      FROM chain_transactions transaction
      JOIN blockchains blockchain ON blockchain.id = transaction.blockchain_id
      JOIN chains chain ON chain.id = blockchain.chain_id
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id;

    IF NOT FOUND OR linked_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'withdrawal transaction hash differs from linked chain transaction'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'confirmed' AND linked_state <> 'confirmed' THEN
        RAISE EXCEPTION 'confirmed withdrawal requires a confirmed chain transaction'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'confirmed' AND
       (linked_chain_code IN ('ethereum', 'bsc') OR linked_chain_code ~ '^evm-[1-9][0-9]*$') AND
       linked_succeeded IS DISTINCT FROM TRUE THEN
        RAISE EXCEPTION 'confirmed EVM withdrawal requires a successful receipt outcome'
            USING ERRCODE = '23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM project_chain_transaction_roles visibility
         WHERE visibility.project_id = NEW.project_id
           AND visibility.chain_transaction_id = NEW.chain_transaction_id
           AND visibility.blockchain_id = NEW.blockchain_id
           AND visibility.role = 'withdrawal'
    ) THEN
        RAISE EXCEPTION 'withdrawal transaction is not visible to its project with withdrawal role'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- Existing settlement rows must already have exact consumed reservation
-- provenance before stronger constraints can be installed.
DO $$
BEGIN
    IF EXISTS (
        SELECT 1
          FROM project_asset_postings posting
         WHERE posting.source_type = 'withdrawal_settlement'
           AND NOT EXISTS (
               SELECT 1
                 FROM withdrawal_reservations reservation
                WHERE reservation.settlement_posting_id = posting.id
                  AND reservation.status = 'consumed'
                  AND reservation.withdrawal_id = posting.withdrawal_id
                  AND reservation.project_asset_account_id = posting.project_asset_account_id
                  AND reservation.project_id = posting.project_id
                  AND reservation.blockchain_id = posting.blockchain_id
                  AND reservation.chain_asset_id = posting.chain_asset_id
                  AND reservation.amount = posting.amount
                  AND reservation.purpose = 'principal'
                  AND posting.role = 'principal'
           )
    ) THEN
        RAISE EXCEPTION 'existing withdrawal settlement lacks exact consumed reservation provenance'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

ALTER TABLE project_asset_postings
    DROP CONSTRAINT fk_project_asset_postings_withdrawal,
    DROP CONSTRAINT ck_project_asset_postings_source;

ALTER TABLE project_asset_postings
    ADD CONSTRAINT fk_project_asset_postings_withdrawal
        FOREIGN KEY (withdrawal_id, project_id, blockchain_id)
        REFERENCES withdrawals(id, project_id, blockchain_id)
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
            role IN ('principal', 'network_fee')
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
    withdrawal_asset UUID;
    withdrawal_transaction_id UUID;
    withdrawal_status VARCHAR(16);
    withdrawal_failure_code VARCHAR(100);
    withdrawal_destination TEXT;
    withdrawal_asset_standard VARCHAR(32);
    withdrawal_asset_decimals INTEGER;
    transaction_fee NUMERIC;
    transaction_raw_fee TEXT;
    transaction_state VARCHAR(16);
    transaction_succeeded BOOLEAN;
    transaction_sender TEXT;
    transaction_chain_code TEXT;
    signer_main_address TEXT;
    native_decimals INTEGER;
    expected_purpose VARCHAR(16);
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
        SELECT withdrawal.amount,
               withdrawal.chain_asset_id,
               withdrawal.chain_transaction_id,
               withdrawal.status,
               withdrawal.failure_code,
               withdrawal.destination_address,
               withdrawal_asset_definition.standard,
               withdrawal_asset_definition.decimals,
               transaction.fee,
               transaction.raw_fee,
               transaction.state,
               transaction.succeeded,
               transaction.sender_address,
               chain.code,
               signer.main_address
          INTO referenced_amount,
               withdrawal_asset,
               withdrawal_transaction_id,
               withdrawal_status,
               withdrawal_failure_code,
               withdrawal_destination,
               withdrawal_asset_standard,
               withdrawal_asset_decimals,
               transaction_fee,
               transaction_raw_fee,
               transaction_state,
               transaction_succeeded,
               transaction_sender,
               transaction_chain_code,
               signer_main_address
          FROM withdrawals withdrawal
          JOIN chain_transactions transaction
            ON transaction.id = withdrawal.chain_transaction_id
           AND transaction.blockchain_id = withdrawal.blockchain_id
          JOIN blockchains blockchain ON blockchain.id = withdrawal.blockchain_id
          JOIN chains chain ON chain.id = blockchain.chain_id
          JOIN chain_assets withdrawal_asset_definition
            ON withdrawal_asset_definition.id = withdrawal.chain_asset_id
           AND withdrawal_asset_definition.blockchain_id = withdrawal.blockchain_id
          LEFT JOIN chain_signer_bindings signer
            ON signer.blockchain_id = withdrawal.blockchain_id
         WHERE withdrawal.id = NEW.withdrawal_id
           AND withdrawal.project_id = NEW.project_id
           AND withdrawal.blockchain_id = NEW.blockchain_id;
        IF NOT FOUND OR transaction_state <> 'confirmed' OR NEW.direction <> 'debit' THEN
            RAISE EXCEPTION 'withdrawal settlement requires one confirmed chain transaction debit'
                USING ERRCODE = '23514';
        END IF;
        IF NOT EXISTS (
            SELECT 1
              FROM project_chain_transaction_roles visibility
             WHERE visibility.project_id = NEW.project_id
               AND visibility.chain_transaction_id = withdrawal_transaction_id
               AND visibility.blockchain_id = NEW.blockchain_id
               AND visibility.role = 'withdrawal'
        ) THEN
            RAISE EXCEPTION 'withdrawal settlement requires project visibility with withdrawal role'
                USING ERRCODE = '23514';
        END IF;

        IF NEW.role = 'principal' THEN
            expected_purpose := 'principal';
            IF withdrawal_status <> 'confirmed' OR
               NEW.chain_asset_id IS DISTINCT FROM withdrawal_asset OR
               NEW.amount IS DISTINCT FROM referenced_amount THEN
                RAISE EXCEPTION 'withdrawal principal settlement must match one confirmed withdrawal asset and amount exactly'
                    USING ERRCODE = '23514';
            END IF;
            IF transaction_chain_code IN ('ethereum', 'bsc') OR
               transaction_chain_code ~ '^evm-[1-9][0-9]*$' THEN
                IF transaction_succeeded IS DISTINCT FROM TRUE OR
                   signer_main_address IS NULL OR
                   lower(transaction_sender) IS DISTINCT FROM lower(signer_main_address) OR
                   withdrawal_asset_standard NOT IN ('native', 'evm_erc20') THEN
                    RAISE EXCEPTION 'EVM principal settlement requires a successful bound-signer transaction'
                        USING ERRCODE = '23514';
                END IF;
                IF NOT EXISTS (
                    SELECT 1
                      FROM chain_events event
                     WHERE event.chain_transaction_id = withdrawal_transaction_id
                       AND event.blockchain_id = NEW.blockchain_id
                       AND event.status = 'canonical'
                       AND event.finality IN ('confirmed', 'finalized')
                       AND event.event_kind = CASE withdrawal_asset_standard
                           WHEN 'native' THEN 'evm_native_transfer'
                           ELSE 'evm_erc20_transfer'
                       END
                       AND EXISTS (
                           SELECT 1
                             FROM chain_effects debit_effect
                            WHERE debit_effect.event_id = event.id
                              AND debit_effect.blockchain_id = event.blockchain_id
                              AND debit_effect.chain_asset_id = withdrawal_asset
                              AND debit_effect.kind = 'balance_delta'
                              AND lower(debit_effect.address) = lower(signer_main_address)
                              AND debit_effect.amount = -referenced_amount
                              AND CASE
                                  WHEN debit_effect.raw_amount ~ '^-[1-9][0-9]*$' AND
                                       length(debit_effect.raw_amount) <= 79
                                  THEN debit_effect.raw_amount::numeric
                              END =
                                  -referenced_amount * power(10::numeric, withdrawal_asset_decimals)
                       )
                       AND EXISTS (
                           SELECT 1
                             FROM chain_effects credit_effect
                            WHERE credit_effect.event_id = event.id
                              AND credit_effect.blockchain_id = event.blockchain_id
                              AND credit_effect.chain_asset_id = withdrawal_asset
                              AND credit_effect.kind = 'balance_delta'
                              AND lower(credit_effect.address) = lower(withdrawal_destination)
                              AND credit_effect.amount = referenced_amount
                              AND CASE
                                  WHEN credit_effect.raw_amount ~ '^[1-9][0-9]*$' AND
                                       length(credit_effect.raw_amount) <= 78
                                  THEN credit_effect.raw_amount::numeric
                              END =
                                  referenced_amount * power(10::numeric, withdrawal_asset_decimals)
                       )
                ) THEN
                    RAISE EXCEPTION 'EVM principal settlement requires exact canonical paired transfer effects'
                        USING ERRCODE = '23514';
                END IF;
            END IF;
        ELSIF NEW.role = 'network_fee' THEN
            expected_purpose := 'network_fee';
            IF NOT (transaction_chain_code IN ('ethereum', 'bsc') OR
                    transaction_chain_code ~ '^evm-[1-9][0-9]*$') THEN
                RAISE EXCEPTION 'v1 withdrawal network-fee settlement is supported only for EVM networks'
                    USING ERRCODE = '23514';
            END IF;
            IF signer_main_address IS NULL OR
               lower(transaction_sender) IS DISTINCT FROM lower(signer_main_address) OR
               transaction_succeeded IS NULL OR
               NOT (
                   (withdrawal_status = 'confirmed' AND transaction_succeeded = TRUE) OR
                   (withdrawal_status = 'failed' AND transaction_succeeded = FALSE AND
                    withdrawal_failure_code = 'protocol_execution_failed')
               ) THEN
                RAISE EXCEPTION 'EVM fee settlement requires a bound-signer confirmed or protocol-failed receipt'
                    USING ERRCODE = '23514';
            END IF;
            SELECT asset.decimals
              INTO native_decimals
              FROM chain_assets asset
             WHERE asset.id = NEW.chain_asset_id
               AND asset.blockchain_id = NEW.blockchain_id
               AND asset.standard = 'native'
               AND asset.amount_model = 'atomic_integer';
            IF NOT FOUND THEN
                RAISE EXCEPTION 'withdrawal network-fee settlement must use the network native asset'
                    USING ERRCODE = '23514';
            END IF;
            IF transaction_fee IS NULL OR transaction_fee <= 0 OR
               NEW.amount IS DISTINCT FROM transaction_fee THEN
                RAISE EXCEPTION 'withdrawal network-fee posting must equal the linked confirmed transaction fee'
                    USING ERRCODE = '23514';
            END IF;
            IF transaction_raw_fee IS NULL OR length(transaction_raw_fee) > 78 OR
               transaction_raw_fee !~ '^(0|[1-9][0-9]*)$' THEN
                RAISE EXCEPTION 'linked EVM transaction fee raw/display values are inconsistent'
                    USING ERRCODE = '23514';
            END IF;
            IF transaction_raw_fee::numeric IS DISTINCT FROM
               transaction_fee * power(10::numeric, native_decimals) THEN
                RAISE EXCEPTION 'linked EVM transaction fee raw/display values are inconsistent'
                    USING ERRCODE = '23514';
            END IF;
            IF NOT EXISTS (
                SELECT 1
                  FROM chain_events event
                  JOIN chain_effects effect
                    ON effect.event_id = event.id
                   AND effect.blockchain_id = event.blockchain_id
                 WHERE event.chain_transaction_id = withdrawal_transaction_id
                   AND event.blockchain_id = NEW.blockchain_id
                   AND event.status = 'canonical'
                   AND event.finality IN ('confirmed', 'finalized')
                   AND event.event_kind = 'evm_transaction_fee'
                   AND effect.chain_asset_id = NEW.chain_asset_id
                   AND effect.kind = 'fee'
                   AND lower(effect.address) = lower(signer_main_address)
                   AND effect.amount = -transaction_fee
                   AND effect.raw_amount = '-' || transaction_raw_fee
            ) THEN
                RAISE EXCEPTION 'EVM fee settlement requires the exact canonical signer fee effect'
                    USING ERRCODE = '23514';
            END IF;
        ELSE
            RAISE EXCEPTION 'unsupported withdrawal settlement posting role %', NEW.role
                USING ERRCODE = '23514';
        END IF;

        IF NOT EXISTS (
            SELECT 1
              FROM withdrawal_reservations reservation
             WHERE reservation.settlement_posting_id = NEW.id
               AND reservation.status = 'consumed'
               AND reservation.withdrawal_id = NEW.withdrawal_id
               AND reservation.project_asset_account_id = NEW.project_asset_account_id
               AND reservation.project_id = NEW.project_id
               AND reservation.blockchain_id = NEW.blockchain_id
               AND reservation.chain_asset_id = NEW.chain_asset_id
               AND reservation.purpose = expected_purpose
               AND (
                   (expected_purpose = 'principal' AND reservation.amount = NEW.amount) OR
                   (expected_purpose = 'network_fee' AND reservation.amount >= NEW.amount)
               )
        ) THEN
            RAISE EXCEPTION 'withdrawal settlement posting requires one matching consumed reservation'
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
    posting_project UUID;
    posting_blockchain UUID;
    posting_asset UUID;
    posting_amount NUMERIC;
    posting_direction VARCHAR(8);
    posting_role VARCHAR(32);
    posting_source VARCHAR(32);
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
        SELECT project_asset_account_id, withdrawal_id, project_id, blockchain_id,
               chain_asset_id, amount, direction, role, source_type
          INTO posting_account, posting_withdrawal, posting_project,
               posting_blockchain, posting_asset, posting_amount,
               posting_direction, posting_role, posting_source
          FROM project_asset_postings
         WHERE id = NEW.settlement_posting_id;
        IF NOT FOUND OR
           posting_account IS DISTINCT FROM NEW.project_asset_account_id OR
           posting_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
           posting_project IS DISTINCT FROM NEW.project_id OR
           posting_blockchain IS DISTINCT FROM NEW.blockchain_id OR
           posting_asset IS DISTINCT FROM NEW.chain_asset_id OR
           posting_direction <> 'debit' OR
           posting_amount > NEW.amount OR
           posting_source <> 'withdrawal_settlement' OR
           (NEW.purpose = 'principal' AND (
               posting_role <> 'principal' OR
               posting_amount IS DISTINCT FROM NEW.amount
           )) OR
           (NEW.purpose = 'network_fee' AND posting_role <> 'network_fee') THEN
            RAISE EXCEPTION 'reservation consumption must reference its matching settlement debit within the held amount'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

-- Reconciliation may only rebroadcast the exact immutable signed intent while
-- holding its own RUNNING lease/fence. Initial signing-worker attempts retain
-- the existing withdrawal lease/fence ownership rules.
ALTER TABLE outbound_broadcast_attempts
    ADD COLUMN reconciliation_case_id UUID,
    ADD COLUMN reconciliation_fencing_token BIGINT;

ALTER TABLE outbound_reconciliation_cases
    ADD CONSTRAINT uq_outbound_reconciliation_attempt_owner
        UNIQUE (id, signed_transaction_intent_id, withdrawal_id, blockchain_id);

ALTER TABLE outbound_broadcast_attempts
    ADD CONSTRAINT fk_outbound_broadcast_attempts_reconciliation
        FOREIGN KEY (
            reconciliation_case_id, signed_transaction_intent_id,
            withdrawal_id, blockchain_id
        )
        REFERENCES outbound_reconciliation_cases (
            id, signed_transaction_intent_id, withdrawal_id, blockchain_id
        )
        MATCH SIMPLE
        ON DELETE RESTRICT,
    ADD CONSTRAINT ck_outbound_broadcast_attempts_reconciliation_owner CHECK (
        (
            reconciliation_case_id IS NULL AND
            reconciliation_fencing_token IS NULL
        ) OR (
            reconciliation_case_id IS NOT NULL AND
            reconciliation_fencing_token IS NOT NULL AND
            reconciliation_fencing_token > 0
        )
    );

CREATE INDEX idx_outbound_broadcast_attempts_reconciliation
    ON outbound_broadcast_attempts (
        reconciliation_case_id, reconciliation_fencing_token, attempt_number
    )
    WHERE reconciliation_case_id IS NOT NULL;

CREATE OR REPLACE FUNCTION validate_new_outbound_broadcast_attempt()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    current_status VARCHAR(32);
    current_fence BIGINT;
    current_owner VARCHAR(255);
    current_lease_expires_at TIMESTAMPTZ;
    intent_fence BIGINT;
BEGIN
    SELECT withdrawal_fencing_token
      INTO intent_fence
      FROM signed_transaction_intents
     WHERE id = NEW.signed_transaction_intent_id
       AND withdrawal_id = NEW.withdrawal_id
       AND blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR intent_fence IS DISTINCT FROM NEW.withdrawal_fencing_token THEN
        RAISE EXCEPTION 'broadcast attempt fencing token must match its immutable signed intent'
            USING ERRCODE = '40001';
    END IF;

    IF NEW.reconciliation_case_id IS NULL AND
       NEW.reconciliation_fencing_token IS NULL THEN
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at
          INTO current_status, current_fence, current_owner, current_lease_expires_at
          FROM withdrawals
         WHERE id = NEW.withdrawal_id
           AND blockchain_id = NEW.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR current_status <> 'signing' OR
           current_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
           current_owner IS DISTINCT FROM NEW.worker_id OR
           current_lease_expires_at IS NULL OR
           current_lease_expires_at <= CURRENT_TIMESTAMP THEN
            RAISE EXCEPTION 'broadcast attempt was created by a stale, expired, or non-signing worker'
                USING ERRCODE = '40001';
        END IF;
    ELSIF NEW.reconciliation_case_id IS NOT NULL AND
          NEW.reconciliation_fencing_token IS NOT NULL THEN
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at
          INTO current_status, current_fence, current_owner, current_lease_expires_at
          FROM outbound_reconciliation_cases
         WHERE id = NEW.reconciliation_case_id
           AND signed_transaction_intent_id = NEW.signed_transaction_intent_id
           AND withdrawal_id = NEW.withdrawal_id
           AND blockchain_id = NEW.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR current_status <> 'running' OR
           current_fence IS DISTINCT FROM NEW.reconciliation_fencing_token OR
           current_owner IS DISTINCT FROM NEW.worker_id OR
           current_lease_expires_at IS NULL OR
           current_lease_expires_at <= CURRENT_TIMESTAMP THEN
            RAISE EXCEPTION 'broadcast attempt was created by a stale, expired, or non-running reconciliation worker'
                USING ERRCODE = '40001';
        END IF;
    ELSE
        RAISE EXCEPTION 'broadcast attempt reconciliation ownership must be wholly null or wholly present'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION protect_outbound_broadcast_attempt()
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
       NEW.reconciliation_case_id IS DISTINCT FROM OLD.reconciliation_case_id OR
       NEW.reconciliation_fencing_token IS DISTINCT FROM OLD.reconciliation_fencing_token OR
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

-- v1 does not replace or bump transactions. One treasury nonce state may have
-- only one allocation that has not reached a terminal protocol outcome.
DO $$
BEGIN
    IF EXISTS (
        SELECT 1
          FROM evm_nonce_allocations
         WHERE status IN ('allocated', 'signed', 'broadcast', 'reconciliation_required')
         GROUP BY nonce_state_id
        HAVING count(*) > 1
    ) THEN
        RAISE EXCEPTION 'cannot enable one-in-flight EVM nonce policy while a nonce state has multiple nonterminal allocations'
            USING ERRCODE = '23505';
    END IF;
END;
$$;

CREATE UNIQUE INDEX uq_evm_nonce_allocations_one_nonterminal_per_state
    ON evm_nonce_allocations (nonce_state_id)
    WHERE status IN (
        'allocated', 'signed', 'broadcast', 'reconciliation_required'
    );

COMMENT ON COLUMN chain_transactions.succeeded IS
    'Nullable receipt-proven protocol execution outcome; a known value is immutable.';
COMMENT ON TABLE project_chain_transaction_roles IS
    'Append-only multi-role project visibility; compatibility project_chain_transactions rows remain.';
COMMENT ON COLUMN outbound_broadcast_attempts.reconciliation_case_id IS
    'When non-NULL, this exact-byte attempt is owned by a matching RUNNING fenced reconciliation case.';

COMMIT;
