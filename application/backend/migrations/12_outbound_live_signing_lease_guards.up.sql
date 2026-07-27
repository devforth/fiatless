BEGIN;

-- Preparation must stop as soon as the database clock reaches the signing
-- lease boundary. clock_timestamp() is intentional: CURRENT_TIMESTAMP is
-- fixed at transaction start and can remain stale during a long signing
-- transaction.
CREATE OR REPLACE FUNCTION validate_new_withdrawal_reservation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    account_status VARCHAR(16);
    withdrawal_status VARCHAR(16);
    withdrawal_asset UUID;
    withdrawal_amount NUMERIC;
    current_fence BIGINT;
    current_owner VARCHAR(255);
    current_lease_expires_at TIMESTAMPTZ;
    asset_standard VARCHAR(32);
    posted_balance NUMERIC;
    reserved_balance NUMERIC;
BEGIN
    IF NEW.status <> 'active' THEN
        RAISE EXCEPTION 'new withdrawal reservation must be active'
            USING ERRCODE = '23514';
    END IF;

    SELECT status, chain_asset_id, amount, lease_fencing_token, lease_owner, lease_expires_at
      INTO withdrawal_status, withdrawal_asset, withdrawal_amount, current_fence, current_owner,
           current_lease_expires_at
      FROM withdrawals
     WHERE id = NEW.withdrawal_id
       AND project_id = NEW.project_id
       AND blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR withdrawal_status <> 'signing' OR
       current_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
       current_owner IS DISTINCT FROM NEW.reserved_by OR
       current_lease_expires_at IS NULL OR
       current_lease_expires_at <= clock_timestamp() THEN
        RAISE EXCEPTION 'withdrawal reservation was attempted by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;

    SELECT status
      INTO account_status
      FROM project_asset_accounts
     WHERE id = NEW.project_asset_account_id
       AND project_id = NEW.project_id
       AND blockchain_id = NEW.blockchain_id
       AND chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR account_status <> 'active' THEN
        RAISE EXCEPTION 'withdrawal reservation requires an active matching project asset account'
            USING ERRCODE = '23514';
    END IF;

    PERFORM validate_outbound_exact_asset_amount(
        NEW.chain_asset_id, NEW.blockchain_id, NEW.amount, NEW.raw_amount
    );

    IF NEW.purpose = 'principal' THEN
        IF NEW.chain_asset_id IS DISTINCT FROM withdrawal_asset OR
           NEW.amount IS DISTINCT FROM withdrawal_amount THEN
            RAISE EXCEPTION 'principal reservation must exactly match withdrawal asset and amount'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        SELECT standard
          INTO asset_standard
          FROM chain_assets
         WHERE id = NEW.chain_asset_id
           AND blockchain_id = NEW.blockchain_id;
        IF asset_standard IS DISTINCT FROM 'native' THEN
            RAISE EXCEPTION 'network-fee reservation must use the network native asset'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT COALESCE(SUM(CASE WHEN direction = 'credit' THEN amount ELSE -amount END), 0)
      INTO posted_balance
      FROM project_asset_postings
     WHERE project_asset_account_id = NEW.project_asset_account_id;
    SELECT COALESCE(SUM(amount), 0)
      INTO reserved_balance
      FROM withdrawal_reservations
     WHERE project_asset_account_id = NEW.project_asset_account_id
       AND status = 'active';
    IF posted_balance - reserved_balance < NEW.amount THEN
        RAISE EXCEPTION 'insufficient confirmed project asset balance for reservation'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION allocate_evm_account_nonce()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    current_nonce NUMERIC;
    current_version BIGINT;
    current_withdrawal_status VARCHAR(16);
    current_withdrawal_fence BIGINT;
    current_withdrawal_owner VARCHAR(255);
    current_lease_expires_at TIMESTAMPTZ;
BEGIN
    IF NEW.status <> 'allocated' THEN
        RAISE EXCEPTION 'new EVM nonce allocation must start allocated'
            USING ERRCODE = '23514';
    END IF;
    SELECT status, lease_fencing_token, lease_owner, lease_expires_at
      INTO current_withdrawal_status, current_withdrawal_fence, current_withdrawal_owner,
           current_lease_expires_at
      FROM withdrawals
     WHERE id = NEW.withdrawal_id
       AND blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR current_withdrawal_status <> 'signing' OR
       current_withdrawal_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
       current_withdrawal_owner IS DISTINCT FROM NEW.allocated_by OR
       current_lease_expires_at IS NULL OR
       current_lease_expires_at <= clock_timestamp() THEN
        RAISE EXCEPTION 'EVM nonce allocation was attempted by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;

    SELECT next_nonce, version
      INTO current_nonce, current_version
      FROM evm_account_nonce_states
     WHERE id = NEW.nonce_state_id
       AND blockchain_id = NEW.blockchain_id
       AND address = NEW.address
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM nonce state identity does not match allocation'
            USING ERRCODE = '23503';
    END IF;

    NEW.nonce := current_nonce;
    NEW.allocation_fencing_token := current_version + 1;
    UPDATE evm_account_nonce_states
       SET next_nonce = current_nonce + 1,
           version = current_version + 1,
           updated_at = clock_timestamp()
     WHERE id = NEW.nonce_state_id
       AND version = current_version;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM nonce state changed during allocation'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION validate_signed_transaction_intent()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    current_status VARCHAR(16);
    current_fence BIGINT;
    current_owner VARCHAR(255);
    current_lease_expires_at TIMESTAMPTZ;
    nonce_status VARCHAR(32);
    nonce_withdrawal_fence BIGINT;
    nonce_owner VARCHAR(255);
    allocated_nonce NUMERIC;
    allocated_address TEXT;
BEGIN
    SELECT status, lease_fencing_token, lease_owner, lease_expires_at
      INTO current_status, current_fence, current_owner, current_lease_expires_at
      FROM withdrawals
     WHERE id = NEW.withdrawal_id
       AND project_id = NEW.project_id
       AND blockchain_id = NEW.blockchain_id
       AND chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR current_status <> 'signing' OR
       current_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
       current_owner IS DISTINCT FROM NEW.signed_by OR
       current_lease_expires_at IS NULL OR
       current_lease_expires_at <= clock_timestamp() THEN
        RAISE EXCEPTION 'signed transaction intent was created by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;
    IF NEW.protocol = 'evm' THEN
        SELECT status, withdrawal_fencing_token, allocated_by, nonce, address
          INTO nonce_status, nonce_withdrawal_fence, nonce_owner, allocated_nonce, allocated_address
          FROM evm_nonce_allocations
         WHERE id = NEW.evm_nonce_allocation_id
           AND withdrawal_id = NEW.withdrawal_id
           AND blockchain_id = NEW.blockchain_id;
        IF NOT FOUND OR nonce_status NOT IN ('allocated', 'reconciliation_required') OR
           nonce_withdrawal_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
           nonce_owner IS DISTINCT FROM NEW.signed_by THEN
            RAISE EXCEPTION 'signed EVM transaction requires its live immutable nonce allocation'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.protocol_identity ->> 'nonce' IS DISTINCT FROM allocated_nonce::text OR
           NEW.protocol_identity ->> 'from_address' IS DISTINCT FROM allocated_address THEN
            RAISE EXCEPTION 'signed EVM protocol identity must match allocated nonce and source address'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.tx_hash !~ '^0x[0-9a-f]{64}$' THEN
            RAISE EXCEPTION 'signed EVM transaction hash must be canonical lowercase 32-byte hex'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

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
           current_lease_expires_at <= clock_timestamp() THEN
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
           current_lease_expires_at <= clock_timestamp() THEN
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

COMMIT;
