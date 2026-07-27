BEGIN;

-- The withdrawal worker is replica-safe only when a signing lease has a
-- monotonic fence. A reclaimed worker keeps the old owner string in memory;
-- the retained token lets every later reservation/signature write reject it.
ALTER TABLE withdrawals
    ADD COLUMN lease_fencing_token BIGINT NOT NULL DEFAULT 0;

UPDATE withdrawals
SET lease_fencing_token = 1
WHERE status = 'signing' AND lease_fencing_token = 0;

ALTER TABLE withdrawals
    ADD CONSTRAINT ck_withdrawals_lease_fencing_token CHECK (
        lease_fencing_token >= 0 AND
        (status <> 'signing' OR lease_fencing_token > 0)
    );

CREATE UNIQUE INDEX uq_withdrawals_outbound_identity
    ON withdrawals (id, project_id, blockchain_id, chain_asset_id);
CREATE UNIQUE INDEX uq_withdrawals_outbound_scope
    ON withdrawals (id, project_id, blockchain_id);
CREATE UNIQUE INDEX uq_chain_effects_outbound_identity
    ON chain_effects (id, blockchain_id, chain_asset_id);

CREATE FUNCTION protect_withdrawal_lease_fence()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.lease_fencing_token < OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'withdrawal lease fencing token cannot decrease'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status = 'queued' AND NEW.status = 'signing' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.last_attempt_at IS NULL THEN
            RAISE EXCEPTION 'a withdrawal signing claim must increment its fence/attempt and record attempt time exactly once'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'withdrawal lease fencing token may change only when queued work is claimed for signing'
            USING ERRCODE = '23514';
    END IF;
    IF NOT (OLD.status = 'queued' AND NEW.status = 'signing') AND
       NEW.attempt_count IS DISTINCT FROM OLD.attempt_count THEN
        RAISE EXCEPTION 'withdrawal attempt count may change only on a fenced signing claim'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'signing' AND NEW.status = 'signing' AND (
       NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
       NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
       NEW.lease_expires_at < OLD.lease_expires_at) THEN
        RAISE EXCEPTION 'running withdrawal lease ownership is fenced and expiry cannot decrease'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER withdrawals_lease_fence_guard
BEFORE UPDATE ON withdrawals
FOR EACH ROW EXECUTE FUNCTION protect_withdrawal_lease_fence();

-- One account is the project/network/asset accounting boundary. Confirmed
-- balance is derived from append-only postings; spendable balance subtracts
-- active reservations. No mutable cached money column can drift from either.
CREATE TABLE project_asset_accounts (
    id UUID PRIMARY KEY,
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    chain_asset_id UUID NOT NULL,
    status VARCHAR(16) NOT NULL DEFAULT 'active'
        CHECK (status IN ('active', 'frozen', 'closed')),
    lock_version BIGINT NOT NULL DEFAULT 0 CHECK (lock_version >= 0),
    status_reason_code VARCHAR(100),
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb
        CHECK (jsonb_typeof(metadata) = 'object'),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_project_asset_accounts_project_asset
        UNIQUE (project_id, chain_asset_id),
    CONSTRAINT uq_project_asset_accounts_identity
        UNIQUE (id, project_id, blockchain_id, chain_asset_id),
    CONSTRAINT fk_project_asset_accounts_asset
        FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES chain_assets(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT ck_project_asset_accounts_reason CHECK (
        (status = 'active' AND status_reason_code IS NULL) OR
        (status <> 'active' AND status_reason_code IS NOT NULL AND btrim(status_reason_code) <> '')
    ),
    CHECK (updated_at >= created_at)
);

CREATE INDEX idx_project_asset_accounts_project
    ON project_asset_accounts (project_id, status, blockchain_id, chain_asset_id);

-- All outbound accounting values share the asset's declared exact amount
-- domain. Atomic assets accept no sub-atomic precision; XRPL issued values
-- retain their protocol 16-significant-digit and exponent bounds.
CREATE FUNCTION validate_outbound_exact_asset_amount(
    checked_chain_asset_id UUID,
    checked_blockchain_id UUID,
    checked_amount NUMERIC,
    checked_raw_amount TEXT
)
RETURNS void
LANGUAGE plpgsql
AS $$
DECLARE
    configured_model VARCHAR(32);
    configured_decimals INTEGER;
    integer_part TEXT;
    fraction_part TEXT;
    significant_digits TEXT;
    first_nonzero INTEGER;
    adjusted_exponent INTEGER;
BEGIN
    SELECT amount_model, decimals
      INTO configured_model, configured_decimals
      FROM chain_assets
     WHERE id = checked_chain_asset_id
       AND blockchain_id = checked_blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'outbound amount asset does not belong to network'
            USING ERRCODE = '23503';
    END IF;
    IF checked_amount <= 0 OR checked_raw_amount IS DISTINCT FROM checked_amount::text THEN
        RAISE EXCEPTION 'outbound amount must be positive exact canonical NUMERIC text'
            USING ERRCODE = '23514';
    END IF;

    IF configured_model = 'atomic_integer' THEN
        IF trunc(checked_amount * power(10::numeric, configured_decimals))
           IS DISTINCT FROM checked_amount * power(10::numeric, configured_decimals) THEN
            RAISE EXCEPTION 'outbound amount exceeds asset decimal precision'
                USING ERRCODE = '23514';
        END IF;
    ELSIF configured_model = 'xrpl_decimal' THEN
        integer_part := split_part(checked_raw_amount, '.', 1);
        fraction_part := CASE
            WHEN strpos(checked_raw_amount, '.') > 0 THEN split_part(checked_raw_amount, '.', 2)
            ELSE ''
        END;
        significant_digits := regexp_replace(
            rtrim(integer_part || fraction_part, '0'), '^0+', ''
        );
        IF length(significant_digits) = 0 OR length(significant_digits) > 16 THEN
            RAISE EXCEPTION 'XRPL outbound amount exceeds canonical significant-digit range'
                USING ERRCODE = '23514';
        END IF;
        integer_part := ltrim(integer_part, '0');
        IF integer_part <> '' THEN
            adjusted_exponent := length(integer_part) - 1;
        ELSE
            first_nonzero := strpos(fraction_part, substr(significant_digits, 1, 1));
            adjusted_exponent := -first_nonzero;
        END IF;
        IF adjusted_exponent < -81 OR adjusted_exponent > 95 THEN
            RAISE EXCEPTION 'XRPL outbound amount exceeds canonical exponent range'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported outbound amount model %', configured_model
            USING ERRCODE = '23514';
    END IF;
END;
$$;

CREATE FUNCTION protect_project_asset_account()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    posting_balance NUMERIC;
    reserved_balance NUMERIC;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'project asset accounts cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'project asset account identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'closed' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'closed project asset accounts are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'active' AND NEW.status IN ('frozen', 'closed')) OR
        (OLD.status = 'frozen' AND NEW.status IN ('active', 'closed'))
    ) THEN
        RAISE EXCEPTION 'invalid project asset account status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status THEN
        IF NEW.lock_version <> OLD.lock_version + 1 THEN
            RAISE EXCEPTION 'project asset account status transition must increment lock_version exactly once'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.lock_version IS DISTINCT FROM OLD.lock_version THEN
        RAISE EXCEPTION 'project asset account lock_version may change only with status'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status = 'closed' THEN
        SELECT COALESCE(SUM(CASE WHEN direction = 'credit' THEN amount ELSE -amount END), 0)
          INTO posting_balance
          FROM project_asset_postings
         WHERE project_asset_account_id = OLD.id;
        SELECT COALESCE(SUM(amount), 0)
          INTO reserved_balance
          FROM withdrawal_reservations
         WHERE project_asset_account_id = OLD.id AND status = 'active';
        IF posting_balance <> 0 OR reserved_balance <> 0 THEN
            RAISE EXCEPTION 'project asset account must have zero posted and reserved balance before closing'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

-- Postings are the confirmed accounting record. Amount is always positive;
-- direction carries the sign so raw numeric values never rely on application
-- convention. Every source is idempotently linked to durable provenance.
CREATE TABLE project_asset_postings (
    id UUID PRIMARY KEY,
    project_asset_account_id UUID NOT NULL,
    project_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    chain_asset_id UUID NOT NULL,
    direction VARCHAR(8) NOT NULL CHECK (direction IN ('credit', 'debit')),
    amount NUMERIC NOT NULL CHECK (
        amount > 0 AND amount::text NOT IN ('NaN', 'Infinity', '-Infinity')
    ),
    raw_amount TEXT NOT NULL CHECK (
        btrim(raw_amount) <> '' AND raw_amount = amount::text
    ),
    role VARCHAR(32) NOT NULL CHECK (role IN (
        'chain_effect', 'principal', 'network_fee', 'rent',
        'issuer_fee', 'adjustment', 'reversal'
    )),
    source_type VARCHAR(32) NOT NULL CHECK (source_type IN (
        'chain_effect', 'withdrawal_settlement', 'operator_adjustment', 'reversal'
    )),
    chain_effect_id UUID,
    withdrawal_id UUID,
    audit_event_id UUID REFERENCES audit_events(id) ON DELETE RESTRICT,
    reverses_posting_id UUID REFERENCES project_asset_postings(id) ON DELETE RESTRICT,
    description TEXT,
    created_by VARCHAR(255) NOT NULL CHECK (btrim(created_by) <> ''),
    effective_at TIMESTAMPTZ(6) NOT NULL,
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_project_asset_postings_identity
        UNIQUE (id, project_asset_account_id, withdrawal_id),
    CONSTRAINT fk_project_asset_postings_account
        FOREIGN KEY (project_asset_account_id, project_id, blockchain_id, chain_asset_id)
        REFERENCES project_asset_accounts(id, project_id, blockchain_id, chain_asset_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_project_asset_postings_effect
        FOREIGN KEY (chain_effect_id, blockchain_id, chain_asset_id)
        REFERENCES chain_effects(id, blockchain_id, chain_asset_id)
        MATCH SIMPLE
        ON DELETE RESTRICT,
    CONSTRAINT fk_project_asset_postings_withdrawal
        FOREIGN KEY (withdrawal_id, project_id, blockchain_id, chain_asset_id)
        REFERENCES withdrawals(id, project_id, blockchain_id, chain_asset_id)
        MATCH SIMPLE
        ON DELETE RESTRICT,
    CONSTRAINT ck_project_asset_postings_source CHECK (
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
    ),
    CHECK (description IS NULL OR btrim(description) <> '')
);

CREATE UNIQUE INDEX uq_project_asset_postings_effect
    ON project_asset_postings (chain_effect_id)
    WHERE chain_effect_id IS NOT NULL;
CREATE UNIQUE INDEX uq_project_asset_postings_withdrawal
    ON project_asset_postings (withdrawal_id, role)
    WHERE withdrawal_id IS NOT NULL;
CREATE UNIQUE INDEX uq_project_asset_postings_adjustment
    ON project_asset_postings (project_asset_account_id, audit_event_id)
    WHERE source_type = 'operator_adjustment';
CREATE UNIQUE INDEX uq_project_asset_postings_reversal
    ON project_asset_postings (reverses_posting_id)
    WHERE reverses_posting_id IS NOT NULL;
CREATE INDEX idx_project_asset_postings_balance
    ON project_asset_postings (project_asset_account_id, created_at, id);

CREATE FUNCTION lock_project_asset_posting_account()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    account_status VARCHAR(16);
BEGIN
    SELECT status
      INTO account_status
      FROM project_asset_accounts
     WHERE id = NEW.project_asset_account_id
       AND project_id = NEW.project_id
       AND blockchain_id = NEW.blockchain_id
       AND chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'posting account identity does not match project/network/asset'
            USING ERRCODE = '23503';
    END IF;
    IF account_status = 'closed' THEN
        RAISE EXCEPTION 'closed project asset account cannot receive postings'
            USING ERRCODE = '23514';
    END IF;
    PERFORM validate_outbound_exact_asset_amount(
        NEW.chain_asset_id, NEW.blockchain_id, NEW.amount, NEW.raw_amount
    );
    RETURN NEW;
END;
$$;

CREATE TRIGGER project_asset_postings_account_guard
BEFORE INSERT ON project_asset_postings
FOR EACH ROW EXECUTE FUNCTION lock_project_asset_posting_account();

CREATE FUNCTION validate_project_asset_posting_reference()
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

CREATE CONSTRAINT TRIGGER project_asset_postings_reference_guard
AFTER INSERT ON project_asset_postings
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION validate_project_asset_posting_reference();

CREATE FUNCTION reject_project_asset_posting_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'project asset postings are append-only'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER project_asset_postings_append_only
BEFORE UPDATE OR DELETE ON project_asset_postings
FOR EACH ROW EXECUTE FUNCTION reject_project_asset_posting_mutation();

CREATE TRIGGER project_asset_accounts_identity_guard
BEFORE UPDATE OR DELETE ON project_asset_accounts
FOR EACH ROW EXECUTE FUNCTION protect_project_asset_account();

-- A reservation is a durable hold, not a lease. It survives worker crashes and
-- retries until an exact posting consumes it or an audited reason releases it.
CREATE TABLE withdrawal_reservations (
    id UUID PRIMARY KEY,
    withdrawal_id UUID NOT NULL,
    project_asset_account_id UUID NOT NULL,
    project_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    chain_asset_id UUID NOT NULL,
    purpose VARCHAR(16) NOT NULL CHECK (purpose IN ('principal', 'network_fee')),
    generation BIGINT NOT NULL DEFAULT 1 CHECK (generation > 0),
    amount NUMERIC NOT NULL CHECK (
        amount > 0 AND amount::text NOT IN ('NaN', 'Infinity', '-Infinity')
    ),
    raw_amount TEXT NOT NULL CHECK (
        btrim(raw_amount) <> '' AND raw_amount = amount::text
    ),
    status VARCHAR(16) NOT NULL DEFAULT 'active'
        CHECK (status IN ('active', 'consumed', 'released')),
    withdrawal_fencing_token BIGINT NOT NULL CHECK (withdrawal_fencing_token > 0),
    reservation_token UUID NOT NULL UNIQUE,
    reserved_by VARCHAR(255) NOT NULL CHECK (btrim(reserved_by) <> ''),
    settlement_posting_id UUID UNIQUE REFERENCES project_asset_postings(id) ON DELETE RESTRICT,
    release_reason_code VARCHAR(100),
    released_by VARCHAR(255),
    terminal_at TIMESTAMPTZ(6),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_withdrawal_reservations_generation
        UNIQUE (withdrawal_id, purpose, generation),
    CONSTRAINT fk_withdrawal_reservations_withdrawal
        FOREIGN KEY (withdrawal_id, project_id, blockchain_id)
        REFERENCES withdrawals(id, project_id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_withdrawal_reservations_account
        FOREIGN KEY (project_asset_account_id, project_id, blockchain_id, chain_asset_id)
        REFERENCES project_asset_accounts(id, project_id, blockchain_id, chain_asset_id)
        ON DELETE RESTRICT,
    CONSTRAINT ck_withdrawal_reservations_result CHECK (
        (
            status = 'active' AND settlement_posting_id IS NULL AND
            release_reason_code IS NULL AND released_by IS NULL AND terminal_at IS NULL
        ) OR (
            status = 'consumed' AND settlement_posting_id IS NOT NULL AND
            release_reason_code IS NULL AND released_by IS NULL AND terminal_at IS NOT NULL
        ) OR (
            status = 'released' AND settlement_posting_id IS NULL AND
            release_reason_code IS NOT NULL AND btrim(release_reason_code) <> '' AND
            released_by IS NOT NULL AND btrim(released_by) <> '' AND terminal_at IS NOT NULL
        )
    ),
    CHECK (terminal_at IS NULL OR terminal_at >= created_at),
    CHECK (updated_at >= created_at)
);

CREATE UNIQUE INDEX uq_withdrawal_reservations_active
    ON withdrawal_reservations (withdrawal_id, purpose)
    WHERE status = 'active';
CREATE INDEX idx_withdrawal_reservations_account_active
    ON withdrawal_reservations (project_asset_account_id, created_at, id)
    WHERE status = 'active';

CREATE FUNCTION validate_new_withdrawal_reservation()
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
    asset_standard VARCHAR(32);
    posted_balance NUMERIC;
    reserved_balance NUMERIC;
BEGIN
    IF NEW.status <> 'active' THEN
        RAISE EXCEPTION 'new withdrawal reservation must be active'
            USING ERRCODE = '23514';
    END IF;

    SELECT status, chain_asset_id, amount, lease_fencing_token, lease_owner
      INTO withdrawal_status, withdrawal_asset, withdrawal_amount, current_fence, current_owner
      FROM withdrawals
     WHERE id = NEW.withdrawal_id
       AND project_id = NEW.project_id
       AND blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR withdrawal_status <> 'signing' OR
       current_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
       current_owner IS DISTINCT FROM NEW.reserved_by THEN
        RAISE EXCEPTION 'withdrawal reservation was attempted by a stale or non-signing worker'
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

CREATE TRIGGER withdrawal_reservations_insert_guard
BEFORE INSERT ON withdrawal_reservations
FOR EACH ROW EXECUTE FUNCTION validate_new_withdrawal_reservation();

CREATE FUNCTION protect_withdrawal_reservation()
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

CREATE TRIGGER withdrawal_reservations_identity_guard
BEFORE UPDATE OR DELETE ON withdrawal_reservations
FOR EACH ROW EXECUTE FUNCTION protect_withdrawal_reservation();

-- EVM nonce allocation is serialized by the state row, not an in-process
-- mutex. The allocation trigger assigns the nonce and monotonic allocation
-- fence while holding that row FOR UPDATE, so replicas cannot collide.
CREATE TABLE evm_account_nonce_states (
    id UUID PRIMARY KEY,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    address TEXT NOT NULL,
    next_nonce NUMERIC NOT NULL,
    observed_pending_nonce NUMERIC NOT NULL,
    observed_at TIMESTAMPTZ(6) NOT NULL,
    observed_block_position BIGINT CHECK (observed_block_position >= 0),
    version BIGINT NOT NULL DEFAULT 0 CHECK (version >= 0),
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb
        CHECK (jsonb_typeof(metadata) = 'object'),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_evm_account_nonce_states_account UNIQUE (blockchain_id, address),
    CONSTRAINT uq_evm_account_nonce_states_identity UNIQUE (id, blockchain_id, address),
    CONSTRAINT ck_evm_account_nonce_states_address CHECK (
        address ~ '^0x[0-9a-f]{40}$'
    ),
    CONSTRAINT ck_evm_account_nonce_states_next CHECK (
        next_nonce >= 0 AND trunc(next_nonce) = next_nonce AND
        next_nonce <= 18446744073709551615::numeric
    ),
    CONSTRAINT ck_evm_account_nonce_states_observed CHECK (
        observed_pending_nonce >= 0 AND trunc(observed_pending_nonce) = observed_pending_nonce AND
        observed_pending_nonce <= 18446744073709551615::numeric AND
        next_nonce >= observed_pending_nonce
    ),
    CHECK (updated_at >= created_at)
);

CREATE FUNCTION validate_evm_nonce_state_network()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    chain_code TEXT;
BEGIN
    SELECT chain.code
      INTO chain_code
      FROM blockchains blockchain
      JOIN chains chain ON chain.id = blockchain.chain_id
     WHERE blockchain.id = NEW.blockchain_id;
    IF NOT FOUND OR NOT (
        chain_code IN ('ethereum', 'bsc') OR
        chain_code ~ '^evm-[1-9][0-9]*$'
    ) THEN
        RAISE EXCEPTION 'EVM nonce state requires Ethereum, BSC, or evm-<positive-id> network'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_account_nonce_states_network_guard
BEFORE INSERT OR UPDATE OF blockchain_id ON evm_account_nonce_states
FOR EACH ROW EXECUTE FUNCTION validate_evm_nonce_state_network();

CREATE FUNCTION protect_evm_nonce_state()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM nonce state cannot be deleted while allocations may exist'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM nonce state identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.next_nonce < OLD.next_nonce OR NEW.version <> OLD.version + 1 THEN
        RAISE EXCEPTION 'EVM nonce state updates require a monotonic nonce and exactly one new version'
            USING ERRCODE = '40001';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM nonce state observation time cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_account_nonce_states_identity_guard
BEFORE UPDATE OR DELETE ON evm_account_nonce_states
FOR EACH ROW EXECUTE FUNCTION protect_evm_nonce_state();

CREATE TABLE evm_nonce_allocations (
    id UUID PRIMARY KEY,
    nonce_state_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    address TEXT NOT NULL,
    withdrawal_id UUID NOT NULL,
    generation BIGINT NOT NULL DEFAULT 1 CHECK (generation > 0),
    nonce NUMERIC NOT NULL,
    allocation_fencing_token BIGINT NOT NULL CHECK (allocation_fencing_token > 0),
    withdrawal_fencing_token BIGINT NOT NULL CHECK (withdrawal_fencing_token > 0),
    allocated_by VARCHAR(255) NOT NULL CHECK (btrim(allocated_by) <> ''),
    status VARCHAR(32) NOT NULL DEFAULT 'allocated' CHECK (status IN (
        'allocated', 'signed', 'broadcast', 'reconciliation_required',
        'confirmed', 'replaced'
    )),
    signed_at TIMESTAMPTZ(6),
    broadcast_at TIMESTAMPTZ(6),
    terminal_at TIMESTAMPTZ(6),
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb
        CHECK (jsonb_typeof(metadata) = 'object'),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_evm_nonce_allocations_nonce UNIQUE (nonce_state_id, nonce),
    CONSTRAINT uq_evm_nonce_allocations_withdrawal_generation UNIQUE (withdrawal_id, generation),
    CONSTRAINT uq_evm_nonce_allocations_fence UNIQUE (nonce_state_id, allocation_fencing_token),
    CONSTRAINT uq_evm_nonce_allocations_identity UNIQUE (id, withdrawal_id, blockchain_id),
    CONSTRAINT fk_evm_nonce_allocations_state
        FOREIGN KEY (nonce_state_id, blockchain_id, address)
        REFERENCES evm_account_nonce_states(id, blockchain_id, address)
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_nonce_allocations_withdrawal
        FOREIGN KEY (withdrawal_id, blockchain_id)
        REFERENCES withdrawals(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT ck_evm_nonce_allocations_nonce CHECK (
        nonce >= 0 AND trunc(nonce) = nonce AND
        nonce <= 18446744073709551615::numeric
    ),
    CONSTRAINT ck_evm_nonce_allocations_lifecycle CHECK (
        (status = 'allocated' AND signed_at IS NULL AND broadcast_at IS NULL AND terminal_at IS NULL) OR
        (status = 'signed' AND signed_at IS NOT NULL AND broadcast_at IS NULL AND terminal_at IS NULL) OR
        (status IN ('broadcast', 'reconciliation_required') AND signed_at IS NOT NULL AND terminal_at IS NULL) OR
        (status IN ('confirmed', 'replaced') AND signed_at IS NOT NULL AND broadcast_at IS NOT NULL AND terminal_at IS NOT NULL)
    ),
    CHECK (signed_at IS NULL OR signed_at >= created_at),
    CHECK (broadcast_at IS NULL OR broadcast_at >= signed_at),
    CHECK (terminal_at IS NULL OR terminal_at >= COALESCE(broadcast_at, signed_at, created_at)),
    CHECK (updated_at >= created_at)
);

CREATE INDEX idx_evm_nonce_allocations_withdrawal
    ON evm_nonce_allocations (withdrawal_id, generation DESC);
CREATE INDEX idx_evm_nonce_allocations_reconciliation
    ON evm_nonce_allocations (updated_at, id)
    WHERE status = 'reconciliation_required';

CREATE FUNCTION allocate_evm_account_nonce()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    current_nonce NUMERIC;
    current_version BIGINT;
    current_withdrawal_status VARCHAR(16);
    current_withdrawal_fence BIGINT;
    current_withdrawal_owner VARCHAR(255);
BEGIN
    IF NEW.status <> 'allocated' THEN
        RAISE EXCEPTION 'new EVM nonce allocation must start allocated'
            USING ERRCODE = '23514';
    END IF;
    SELECT status, lease_fencing_token, lease_owner
      INTO current_withdrawal_status, current_withdrawal_fence, current_withdrawal_owner
      FROM withdrawals
     WHERE id = NEW.withdrawal_id
       AND blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR current_withdrawal_status <> 'signing' OR
       current_withdrawal_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
       current_withdrawal_owner IS DISTINCT FROM NEW.allocated_by THEN
        RAISE EXCEPTION 'EVM nonce allocation was attempted by a stale or non-signing worker'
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
           updated_at = CURRENT_TIMESTAMP
     WHERE id = NEW.nonce_state_id
       AND version = current_version;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM nonce state changed during allocation'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_nonce_allocations_allocator
BEFORE INSERT ON evm_nonce_allocations
FOR EACH ROW EXECUTE FUNCTION allocate_evm_account_nonce();

CREATE FUNCTION protect_evm_nonce_allocation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM nonce allocations cannot be deleted or reused'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.nonce_state_id IS DISTINCT FROM OLD.nonce_state_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.nonce IS DISTINCT FROM OLD.nonce OR
       NEW.allocation_fencing_token IS DISTINCT FROM OLD.allocation_fencing_token OR
       NEW.withdrawal_fencing_token IS DISTINCT FROM OLD.withdrawal_fencing_token OR
       NEW.allocated_by IS DISTINCT FROM OLD.allocated_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM nonce allocation identity and fences are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('confirmed', 'replaced') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM nonce allocations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.signed_at IS NOT NULL AND NEW.signed_at IS DISTINCT FROM OLD.signed_at THEN
        RAISE EXCEPTION 'EVM nonce allocation signed timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.broadcast_at IS NOT NULL AND NEW.broadcast_at IS DISTINCT FROM OLD.broadcast_at THEN
        RAISE EXCEPTION 'EVM nonce allocation broadcast timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'allocated' AND NEW.status IN ('signed', 'reconciliation_required')) OR
        (OLD.status = 'signed' AND NEW.status IN ('broadcast', 'reconciliation_required')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirmed', 'replaced', 'reconciliation_required')) OR
        (OLD.status = 'reconciliation_required' AND NEW.status IN ('signed', 'broadcast', 'confirmed', 'replaced'))
    ) THEN
        RAISE EXCEPTION 'invalid EVM nonce allocation status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_nonce_allocations_identity_guard
BEFORE UPDATE OR DELETE ON evm_nonce_allocations
FOR EACH ROW EXECUTE FUNCTION protect_evm_nonce_allocation();

-- Signed bytes and deterministic transaction identity are persisted before a
-- network call. The row is immutable forever; mutable delivery observations
-- live in broadcast attempts and reconciliation cases below.
CREATE TABLE signed_transaction_intents (
    id UUID PRIMARY KEY,
    withdrawal_id UUID NOT NULL,
    project_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    chain_asset_id UUID NOT NULL,
    signing_generation BIGINT NOT NULL CHECK (signing_generation > 0),
    withdrawal_fencing_token BIGINT NOT NULL CHECK (withdrawal_fencing_token > 0),
    protocol VARCHAR(16) NOT NULL CHECK (protocol IN ('evm', 'tron', 'solana', 'xrpl', 'bitcoin')),
    protocol_identity JSONB NOT NULL CHECK (jsonb_typeof(protocol_identity) = 'object'),
    evm_nonce_allocation_id UUID,
    tx_hash TEXT NOT NULL CHECK (btrim(tx_hash) <> ''),
    signed_transaction_bytes BYTEA NOT NULL CHECK (
        octet_length(signed_transaction_bytes) BETWEEN 1 AND 1048576
    ),
    signed_transaction_sha256 BYTEA NOT NULL CHECK (
        octet_length(signed_transaction_sha256) = 32
    ),
    serializer VARCHAR(64) NOT NULL CHECK (btrim(serializer) <> ''),
    signer_key_reference VARCHAR(512) NOT NULL CHECK (btrim(signer_key_reference) <> ''),
    signer_key_version VARCHAR(255) NOT NULL CHECK (btrim(signer_key_version) <> ''),
    signed_by VARCHAR(255) NOT NULL CHECK (btrim(signed_by) <> ''),
    signed_at TIMESTAMPTZ(6) NOT NULL,
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_signed_transaction_intents_withdrawal_generation
        UNIQUE (withdrawal_id, signing_generation),
    CONSTRAINT uq_signed_transaction_intents_network_hash
        UNIQUE (blockchain_id, tx_hash),
    CONSTRAINT uq_signed_transaction_intents_network_bytes
        UNIQUE (blockchain_id, signed_transaction_sha256),
    CONSTRAINT uq_signed_transaction_intents_identity
        UNIQUE (id, withdrawal_id, blockchain_id),
    CONSTRAINT fk_signed_transaction_intents_withdrawal
        FOREIGN KEY (withdrawal_id, project_id, blockchain_id, chain_asset_id)
        REFERENCES withdrawals(id, project_id, blockchain_id, chain_asset_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_signed_transaction_intents_evm_nonce
        FOREIGN KEY (evm_nonce_allocation_id, withdrawal_id, blockchain_id)
        REFERENCES evm_nonce_allocations(id, withdrawal_id, blockchain_id)
        MATCH SIMPLE
        ON DELETE RESTRICT,
    CONSTRAINT ck_signed_transaction_intents_protocol_nonce CHECK (
        (protocol = 'evm' AND evm_nonce_allocation_id IS NOT NULL) OR
        (protocol <> 'evm' AND evm_nonce_allocation_id IS NULL)
    ),
    CHECK (signed_at >= created_at - INTERVAL '10 minutes')
);

CREATE INDEX idx_signed_transaction_intents_withdrawal
    ON signed_transaction_intents (withdrawal_id, signing_generation DESC);

CREATE FUNCTION validate_signed_transaction_intent()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    current_status VARCHAR(16);
    current_fence BIGINT;
    current_owner VARCHAR(255);
    nonce_status VARCHAR(32);
    nonce_withdrawal_fence BIGINT;
    nonce_owner VARCHAR(255);
    allocated_nonce NUMERIC;
    allocated_address TEXT;
BEGIN
    SELECT status, lease_fencing_token, lease_owner
      INTO current_status, current_fence, current_owner
      FROM withdrawals
     WHERE id = NEW.withdrawal_id
       AND project_id = NEW.project_id
       AND blockchain_id = NEW.blockchain_id
       AND chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR current_status <> 'signing' OR
       current_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
       current_owner IS DISTINCT FROM NEW.signed_by THEN
        RAISE EXCEPTION 'signed transaction intent was created by a stale or non-signing worker'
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

CREATE TRIGGER signed_transaction_intents_insert_guard
BEFORE INSERT ON signed_transaction_intents
FOR EACH ROW EXECUTE FUNCTION validate_signed_transaction_intent();

CREATE FUNCTION reject_signed_transaction_intent_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'signed transaction identity and bytes are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER signed_transaction_intents_immutable
BEFORE UPDATE OR DELETE ON signed_transaction_intents
FOR EACH ROW EXECUTE FUNCTION reject_signed_transaction_intent_mutation();

CREATE TABLE outbound_broadcast_attempts (
    id UUID PRIMARY KEY,
    signed_transaction_intent_id UUID NOT NULL,
    withdrawal_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    attempt_number INTEGER NOT NULL CHECK (attempt_number > 0),
    attempt_token UUID NOT NULL UNIQUE,
    withdrawal_fencing_token BIGINT NOT NULL CHECK (withdrawal_fencing_token > 0),
    provider VARCHAR(100) NOT NULL CHECK (btrim(provider) <> ''),
    worker_id VARCHAR(255) NOT NULL CHECK (btrim(worker_id) <> ''),
    status VARCHAR(16) NOT NULL DEFAULT 'started'
        CHECK (status IN ('started', 'accepted', 'rejected', 'ambiguous')),
    provider_reference TEXT,
    safe_error_code VARCHAR(100),
    safe_context JSONB NOT NULL DEFAULT '{}'::jsonb
        CHECK (jsonb_typeof(safe_context) = 'object'),
    started_at TIMESTAMPTZ(6) NOT NULL,
    completed_at TIMESTAMPTZ(6),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_outbound_broadcast_attempt_number
        UNIQUE (signed_transaction_intent_id, attempt_number),
    CONSTRAINT uq_outbound_broadcast_attempts_identity
        UNIQUE (id, signed_transaction_intent_id),
    CONSTRAINT fk_outbound_broadcast_attempts_intent
        FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id)
        REFERENCES signed_transaction_intents(id, withdrawal_id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT ck_outbound_broadcast_attempt_result CHECK (
        (
            status = 'started' AND completed_at IS NULL AND
            provider_reference IS NULL AND safe_error_code IS NULL
        ) OR (
            status = 'accepted' AND completed_at IS NOT NULL AND
            provider_reference IS NOT NULL AND btrim(provider_reference) <> '' AND
            safe_error_code IS NULL
        ) OR (
            status IN ('rejected', 'ambiguous') AND completed_at IS NOT NULL AND
            safe_error_code IS NOT NULL AND btrim(safe_error_code) <> ''
        )
    ),
    CHECK (started_at >= created_at - INTERVAL '10 minutes'),
    CHECK (completed_at IS NULL OR completed_at >= started_at),
    CHECK (updated_at >= created_at)
);

CREATE INDEX idx_outbound_broadcast_attempts_started
    ON outbound_broadcast_attempts (started_at, id)
    WHERE status = 'started';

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

-- A provider timeout or crash-after-attempt is never represented as a normal
-- retry. It creates a durable reconciliation case, with a leased worker path
-- and an explicit operator-attention state when automation cannot prove the
-- transaction outcome.
CREATE TABLE outbound_reconciliation_cases (
    id UUID PRIMARY KEY,
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    withdrawal_id UUID NOT NULL,
    signed_transaction_intent_id UUID NOT NULL,
    broadcast_attempt_id UUID,
    generation BIGINT NOT NULL DEFAULT 1 CHECK (generation > 0),
    reason_code VARCHAR(100) NOT NULL CHECK (btrim(reason_code) <> ''),
    status VARCHAR(32) NOT NULL DEFAULT 'pending' CHECK (status IN (
        'pending', 'running', 'retry', 'operator_attention', 'resolved', 'cancelled'
    )),
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    max_attempts INTEGER NOT NULL DEFAULT 20 CHECK (max_attempts > 0),
    next_attempt_at TIMESTAMPTZ(6) DEFAULT CURRENT_TIMESTAMP,
    last_attempt_at TIMESTAMPTZ(6),
    lease_owner VARCHAR(255),
    lease_acquired_at TIMESTAMPTZ(6),
    lease_expires_at TIMESTAMPTZ(6),
    lease_fencing_token BIGINT NOT NULL DEFAULT 0 CHECK (lease_fencing_token >= 0),
    last_safe_error_code VARCHAR(100),
    last_error_at TIMESTAMPTZ(6),
    safe_context JSONB NOT NULL DEFAULT '{}'::jsonb
        CHECK (jsonb_typeof(safe_context) = 'object'),
    attention_reason_code VARCHAR(100),
    attention_requested_at TIMESTAMPTZ(6),
    resolution_code VARCHAR(100),
    resolution_actor_id VARCHAR(255),
    resolution_audit_event_id UUID REFERENCES audit_events(id) ON DELETE RESTRICT,
    resolved_at TIMESTAMPTZ(6),
    created_by VARCHAR(255) NOT NULL CHECK (btrim(created_by) <> ''),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_outbound_reconciliation_generation
        UNIQUE (signed_transaction_intent_id, generation),
    CONSTRAINT fk_outbound_reconciliation_intent
        FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id)
        REFERENCES signed_transaction_intents(id, withdrawal_id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_outbound_reconciliation_attempt
        FOREIGN KEY (broadcast_attempt_id, signed_transaction_intent_id)
        REFERENCES outbound_broadcast_attempts(id, signed_transaction_intent_id)
        MATCH SIMPLE
        ON DELETE RESTRICT,
    CONSTRAINT ck_outbound_reconciliation_attempts CHECK (attempt_count <= max_attempts),
    CONSTRAINT ck_outbound_reconciliation_queue CHECK (
        (status IN ('pending', 'retry') AND next_attempt_at IS NOT NULL) OR
        (status NOT IN ('pending', 'retry') AND next_attempt_at IS NULL)
    ),
    CONSTRAINT ck_outbound_reconciliation_lease CHECK (
        (
            status = 'running' AND lease_owner IS NOT NULL AND btrim(lease_owner) <> '' AND
            lease_acquired_at IS NOT NULL AND lease_expires_at IS NOT NULL AND
            lease_expires_at > lease_acquired_at AND lease_fencing_token > 0
        ) OR (
            status <> 'running' AND lease_owner IS NULL AND
            lease_acquired_at IS NULL AND lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_outbound_reconciliation_error CHECK (
        (last_safe_error_code IS NULL AND last_error_at IS NULL) OR
        (last_safe_error_code IS NOT NULL AND btrim(last_safe_error_code) <> '' AND last_error_at IS NOT NULL)
    ),
    CONSTRAINT ck_outbound_reconciliation_attention CHECK (
        (
            attention_reason_code IS NULL AND attention_requested_at IS NULL AND
            status <> 'operator_attention'
        ) OR (
            attention_reason_code IS NOT NULL AND btrim(attention_reason_code) <> '' AND
            attention_requested_at IS NOT NULL AND
            status IN ('operator_attention', 'resolved', 'cancelled')
        )
    ),
    CONSTRAINT ck_outbound_reconciliation_resolution CHECK (
        (
            status IN ('resolved', 'cancelled') AND
            resolution_code IS NOT NULL AND btrim(resolution_code) <> '' AND
            resolution_actor_id IS NOT NULL AND btrim(resolution_actor_id) <> '' AND resolved_at IS NOT NULL
        ) OR (
            status NOT IN ('resolved', 'cancelled') AND
            resolution_code IS NULL AND resolution_actor_id IS NULL AND
            resolution_audit_event_id IS NULL AND resolved_at IS NULL
        )
    ),
    CHECK (last_attempt_at IS NULL OR last_attempt_at >= created_at),
    CHECK (last_error_at IS NULL OR last_error_at >= created_at),
    CHECK (attention_requested_at IS NULL OR attention_requested_at >= created_at),
    CHECK (resolved_at IS NULL OR resolved_at >= created_at),
    CHECK (updated_at >= created_at)
);

CREATE INDEX idx_outbound_reconciliation_ready
    ON outbound_reconciliation_cases (next_attempt_at, created_at, id)
    WHERE status IN ('pending', 'retry');
CREATE INDEX idx_outbound_reconciliation_expired_lease
    ON outbound_reconciliation_cases (lease_expires_at, id)
    WHERE status = 'running';
CREATE INDEX idx_outbound_reconciliation_attention
    ON outbound_reconciliation_cases (attention_requested_at, id)
    WHERE status = 'operator_attention';

CREATE FUNCTION validate_new_outbound_reconciliation_case()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    intent_project UUID;
BEGIN
    IF NEW.status <> 'pending' OR NEW.attempt_count <> 0 OR NEW.lease_fencing_token <> 0 THEN
        RAISE EXCEPTION 'new outbound reconciliation case must start pending and unclaimed'
            USING ERRCODE = '23514';
    END IF;
    SELECT project_id
      INTO intent_project
      FROM signed_transaction_intents
     WHERE id = NEW.signed_transaction_intent_id
       AND withdrawal_id = NEW.withdrawal_id
       AND blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR intent_project IS DISTINCT FROM NEW.project_id THEN
        RAISE EXCEPTION 'outbound reconciliation project must match signed transaction intent'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER outbound_reconciliation_cases_insert_guard
BEFORE INSERT ON outbound_reconciliation_cases
FOR EACH ROW EXECUTE FUNCTION validate_new_outbound_reconciliation_case();

CREATE FUNCTION protect_outbound_reconciliation_case()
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

CREATE TRIGGER outbound_reconciliation_cases_identity_guard
BEFORE UPDATE OR DELETE ON outbound_reconciliation_cases
FOR EACH ROW EXECUTE FUNCTION protect_outbound_reconciliation_case();

COMMENT ON COLUMN project_asset_postings.amount IS
    'Positive exact posting magnitude stored as unbounded PostgreSQL NUMERIC; direction carries the sign.';
COMMENT ON TABLE withdrawal_reservations IS
    'Durable exact balance holds shared by every withdrawal/sweep-capable replica.';
COMMENT ON COLUMN signed_transaction_intents.signed_transaction_bytes IS
    'Immutable signed wire bytes persisted before broadcast; never log or return this column.';
COMMENT ON TABLE outbound_reconciliation_cases IS
    'Durable crash/ambiguous-broadcast reconciliation with explicit operator-attention lifecycle.';

COMMIT;
