BEGIN;

-- V1 is deliberately single-tenant. The deterministic project makes bootstrap
-- API keys project-scoped without hiding an implicit tenant in application
-- code. The metadata marker lets the down migration remove only a row created
-- by this migration and only while it remains unreferenced.
INSERT INTO projects (id, slug, name, status, metadata)
VALUES (
    '00000000-0000-0000-0000-000000000001',
    'default',
    'Default project',
    'active',
    '{"provisioned_by":"migration:6_external_api_foundation"}'::jsonb
)
ON CONFLICT (id) DO NOTHING;

-- Migration 3 introduced the canonical on-chain deployment but omitted its
-- logical coin identity. Every row existing before this migration came from a
-- legacy token, so the backfill is deterministic. Abort rather than inventing
-- a coin if an out-of-band canonical row has no legacy mapping.
ALTER TABLE chain_assets ADD COLUMN coin_id UUID;

UPDATE chain_assets asset
SET coin_id = token.coin_id
FROM tokens token
WHERE token.id = asset.legacy_token_id;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM chain_assets WHERE coin_id IS NULL) THEN
        RAISE EXCEPTION 'cannot backfill chain_assets.coin_id from legacy token identity'
            USING ERRCODE = '23502';
    END IF;
END;
$$;

ALTER TABLE chain_assets
    ALTER COLUMN coin_id SET NOT NULL,
    ADD CONSTRAINT fk_chain_assets_coin
        FOREIGN KEY (coin_id) REFERENCES coins(id) ON DELETE RESTRICT;

CREATE INDEX idx_chain_assets_coin ON chain_assets (coin_id, blockchain_id, id);

-- Mutable validation/activation state is separate from immutable asset
-- identity. Capabilities fail closed: only active assets may advertise money
-- operations, and every active asset must retain the exact verification point
-- and allowlist revision used to approve it.
CREATE TABLE chain_asset_states (
    chain_asset_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    state VARCHAR(32) NOT NULL CHECK (state IN (
        'pending_validation', 'pending_backfill', 'active', 'quarantined', 'rejected'
    )),
    reason_code VARCHAR(100),
    deposit_enabled BOOLEAN NOT NULL DEFAULT false,
    withdraw_enabled BOOLEAN NOT NULL DEFAULT false,
    sweep_enabled BOOLEAN NOT NULL DEFAULT false,
    allowlist_revision BIGINT NOT NULL CHECK (allowlist_revision > 0),
    verified_position BIGINT CHECK (verified_position >= 0),
    verified_block_hash TEXT,
    verification JSONB NOT NULL DEFAULT '{}'::jsonb
        CHECK (jsonb_typeof(verification) = 'object'),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (chain_asset_id),
    CONSTRAINT uq_chain_asset_states_asset_blockchain
        UNIQUE (chain_asset_id, blockchain_id),
    CONSTRAINT fk_chain_asset_states_asset
        FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES chain_assets(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_chain_asset_states_allowlist
        FOREIGN KEY (blockchain_id, allowlist_revision)
        REFERENCES asset_allowlist_revisions(blockchain_id, revision)
        ON DELETE RESTRICT,
    CONSTRAINT ck_chain_asset_states_reason CHECK (
        (state = 'active' AND reason_code IS NULL) OR
        (state <> 'active' AND reason_code IS NOT NULL AND btrim(reason_code) <> '')
    ),
    CONSTRAINT ck_chain_asset_states_capabilities CHECK (
        state = 'active' OR
        (NOT deposit_enabled AND NOT withdraw_enabled AND NOT sweep_enabled)
    ),
    CONSTRAINT ck_chain_asset_states_verification CHECK (
        state <> 'active' OR verified_position IS NOT NULL
    ),
    CONSTRAINT ck_chain_asset_states_hash CHECK (
        verified_block_hash IS NULL OR btrim(verified_block_hash) <> ''
    ),
    CHECK (updated_at >= created_at)
);

CREATE INDEX idx_chain_asset_states_listing
    ON chain_asset_states (blockchain_id, state, created_at DESC, chain_asset_id DESC);

INSERT INTO chain_asset_states (
    chain_asset_id,
    blockchain_id,
    state,
    reason_code,
    allowlist_revision,
    verification
)
SELECT
    id,
    blockchain_id,
    'pending_validation',
    'awaiting_initial_validation',
    registered_revision,
    '{"source":"migration:6_external_api_foundation"}'::jsonb
FROM chain_assets;

-- A deposit wallet row is both the project-owned resource and its durable
-- allocation job. Wallet allocation happens after the API transaction, so the
-- legacy wallet FK is nullable until the worker completes. `id` is reserved up
-- front and can later be reused as the deterministic legacy wallet ID, making
-- a crash after wallet insertion recoverable without allocating twice.
CREATE TABLE deposit_wallets (
    id UUID PRIMARY KEY,
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    wallet_id UUID UNIQUE REFERENCES wallets(id) ON DELETE RESTRICT,
    external_id VARCHAR(255) NOT NULL CHECK (btrim(external_id) <> ''),
    requested_address_type VARCHAR(32) NOT NULL
        CHECK (btrim(requested_address_type) <> ''),
    actual_address_type VARCHAR(32),
    address TEXT,
    routing_tag BIGINT CHECK (routing_tag BETWEEN 0 AND 4294967295),
    status VARCHAR(16) NOT NULL DEFAULT 'queued'
        CHECK (status IN ('queued', 'allocating', 'active', 'failed')),
    history_sync_status VARCHAR(16) NOT NULL DEFAULT 'pending'
        CHECK (history_sync_status IN ('pending', 'running', 'completed', 'failed')),
    history_sync_failure_code VARCHAR(100),
    history_sync_failure_message TEXT,
    history_sync_failure_retryable BOOLEAN,
    history_sync_completed_at TIMESTAMPTZ(6),
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    max_attempts INTEGER NOT NULL DEFAULT 10 CHECK (max_attempts > 0),
    next_attempt_at TIMESTAMPTZ(6) DEFAULT CURRENT_TIMESTAMP,
    last_attempt_at TIMESTAMPTZ(6),
    lease_owner VARCHAR(255),
    lease_acquired_at TIMESTAMPTZ(6),
    lease_expires_at TIMESTAMPTZ(6),
    last_error TEXT,
    last_error_at TIMESTAMPTZ(6),
    failure_code VARCHAR(100),
    failure_message TEXT,
    failure_retryable BOOLEAN,
    completed_at TIMESTAMPTZ(6),
    requested_by VARCHAR(255) NOT NULL CHECK (btrim(requested_by) <> ''),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_deposit_wallets_project_network_external
        UNIQUE (project_id, blockchain_id, external_id),
    CONSTRAINT uq_deposit_wallets_id_blockchain UNIQUE (id, blockchain_id),
    CONSTRAINT ck_deposit_wallets_allocation CHECK (
        (
            status = 'active' AND
            wallet_id IS NOT NULL AND
            address IS NOT NULL AND btrim(address) <> '' AND
            actual_address_type IS NOT NULL AND btrim(actual_address_type) <> '' AND
            completed_at IS NOT NULL
        ) OR (
            status <> 'active' AND
            wallet_id IS NULL AND
            address IS NULL AND
            actual_address_type IS NULL AND
            routing_tag IS NULL
        )
    ),
    CONSTRAINT ck_deposit_wallets_terminal CHECK (
        (status IN ('active', 'failed') AND completed_at IS NOT NULL) OR
        (status NOT IN ('active', 'failed') AND completed_at IS NULL)
    ),
    CONSTRAINT ck_deposit_wallets_attempts CHECK (attempt_count <= max_attempts),
    CONSTRAINT ck_deposit_wallets_queue CHECK (
        (status = 'queued' AND next_attempt_at IS NOT NULL) OR
        (status <> 'queued' AND next_attempt_at IS NULL)
    ),
    CONSTRAINT ck_deposit_wallets_lease CHECK (
        (
            status = 'allocating' AND
            lease_owner IS NOT NULL AND btrim(lease_owner) <> '' AND
            lease_acquired_at IS NOT NULL AND
            lease_expires_at IS NOT NULL AND
            lease_expires_at > lease_acquired_at
        ) OR (
            status <> 'allocating' AND
            lease_owner IS NULL AND
            lease_acquired_at IS NULL AND
            lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_deposit_wallets_error CHECK (
        (last_error IS NULL AND last_error_at IS NULL) OR
        (last_error IS NOT NULL AND btrim(last_error) <> '' AND last_error_at IS NOT NULL)
    ),
    CONSTRAINT ck_deposit_wallets_public_failure CHECK (
        (
            status = 'failed' AND
            failure_code IS NOT NULL AND btrim(failure_code) <> '' AND
            failure_message IS NOT NULL AND btrim(failure_message) <> '' AND
            failure_retryable IS NOT NULL
        ) OR (
            status <> 'failed' AND
            failure_code IS NULL AND failure_message IS NULL AND failure_retryable IS NULL
        )
    ),
    CONSTRAINT ck_deposit_wallets_history_result CHECK (
        (
            history_sync_status = 'failed' AND
            history_sync_failure_code IS NOT NULL AND btrim(history_sync_failure_code) <> '' AND
            history_sync_failure_message IS NOT NULL AND btrim(history_sync_failure_message) <> '' AND
            history_sync_failure_retryable IS NOT NULL AND
            history_sync_completed_at IS NULL
        ) OR (
            history_sync_status = 'completed' AND
            history_sync_failure_code IS NULL AND
            history_sync_failure_message IS NULL AND
            history_sync_failure_retryable IS NULL AND
            history_sync_completed_at IS NOT NULL
        ) OR (
            history_sync_status IN ('pending', 'running') AND
            history_sync_failure_code IS NULL AND
            history_sync_failure_message IS NULL AND
            history_sync_failure_retryable IS NULL AND
            history_sync_completed_at IS NULL
        )
    ),
    CHECK (last_attempt_at IS NULL OR last_attempt_at >= created_at),
    CHECK (last_error_at IS NULL OR last_error_at >= created_at),
    CHECK (history_sync_completed_at IS NULL OR history_sync_completed_at >= created_at),
    CHECK (completed_at IS NULL OR completed_at >= created_at),
    CHECK (updated_at >= created_at)
);

CREATE INDEX idx_deposit_wallets_listing
    ON deposit_wallets (project_id, created_at DESC, id DESC);
CREATE INDEX idx_deposit_wallets_ready
    ON deposit_wallets (next_attempt_at, created_at, id)
    WHERE status = 'queued';
CREATE INDEX idx_deposit_wallets_expired_lease
    ON deposit_wallets (lease_expires_at, id)
    WHERE status = 'allocating';

CREATE FUNCTION validate_deposit_wallet_attachment()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    attached_address TEXT;
BEGIN
    IF NEW.wallet_id IS NULL THEN
        RETURN NEW;
    END IF;

    SELECT wallet.address
      INTO attached_address
      FROM wallets wallet
      JOIN wallet_meta metadata ON metadata.id = wallet.meta_id
     WHERE wallet.id = NEW.wallet_id
       AND metadata.blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'deposit wallet attachment does not belong to requested blockchain'
            USING ERRCODE = '23503';
    END IF;
    IF attached_address IS DISTINCT FROM NEW.address THEN
        RAISE EXCEPTION 'deposit wallet address differs from attached wallet address'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER deposit_wallets_attachment_guard
BEFORE INSERT OR UPDATE OF wallet_id, blockchain_id, address ON deposit_wallets
FOR EACH ROW EXECUTE FUNCTION validate_deposit_wallet_attachment();

CREATE FUNCTION protect_deposit_wallet_identity()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.external_id IS DISTINCT FROM OLD.external_id OR
       NEW.requested_address_type IS DISTINCT FROM OLD.requested_address_type OR
       NEW.requested_by IS DISTINCT FROM OLD.requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'deposit wallet command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.wallet_id IS NOT NULL AND (
       NEW.wallet_id IS DISTINCT FROM OLD.wallet_id OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.actual_address_type IS DISTINCT FROM OLD.actual_address_type OR
       NEW.routing_tag IS DISTINCT FROM OLD.routing_tag) THEN
        RAISE EXCEPTION 'allocated deposit wallet identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status = 'failed' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'failed deposit wallet command is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('allocating', 'failed')) OR
        (OLD.status = 'allocating' AND NEW.status IN ('queued', 'active', 'failed'))
    ) THEN
        RAISE EXCEPTION 'invalid deposit wallet status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER deposit_wallets_identity_guard
BEFORE UPDATE ON deposit_wallets
FOR EACH ROW EXECUTE FUNCTION protect_deposit_wallet_identity();

CREATE TABLE deposit_wallet_requested_assets (
    deposit_wallet_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    chain_asset_id UUID NOT NULL,
    allowlist_revision BIGINT NOT NULL CHECK (allowlist_revision > 0),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (deposit_wallet_id, chain_asset_id),
    CONSTRAINT fk_deposit_requested_assets_wallet
        FOREIGN KEY (deposit_wallet_id, blockchain_id)
        REFERENCES deposit_wallets(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_deposit_requested_assets_asset
        FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES chain_assets(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_deposit_requested_assets_allowlist
        FOREIGN KEY (blockchain_id, allowlist_revision)
        REFERENCES asset_allowlist_revisions(blockchain_id, revision)
        ON DELETE RESTRICT
);

CREATE INDEX idx_deposit_requested_assets_asset
    ON deposit_wallet_requested_assets (chain_asset_id, deposit_wallet_id);

CREATE FUNCTION validate_deposit_requested_asset_state()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    configured_state VARCHAR(32);
    configured_deposit BOOLEAN;
    configured_revision BIGINT;
BEGIN
    SELECT state, deposit_enabled, allowlist_revision
      INTO configured_state, configured_deposit, configured_revision
      FROM chain_asset_states
     WHERE chain_asset_id = NEW.chain_asset_id
       AND blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'requested deposit asset does not belong to wallet blockchain'
            USING ERRCODE = '23503';
    END IF;
    IF configured_state <> 'active' OR NOT configured_deposit THEN
        RAISE EXCEPTION 'requested deposit asset is not active for deposits'
            USING ERRCODE = '23514';
    END IF;
    IF configured_revision IS DISTINCT FROM NEW.allowlist_revision THEN
        RAISE EXCEPTION 'requested deposit asset allowlist revision is stale'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER deposit_requested_assets_state_guard
BEFORE INSERT ON deposit_wallet_requested_assets
FOR EACH ROW EXECUTE FUNCTION validate_deposit_requested_asset_state();

CREATE FUNCTION reject_deposit_requested_asset_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'requested deposit assets are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER deposit_requested_assets_immutable
BEFORE UPDATE OR DELETE ON deposit_wallet_requested_assets
FOR EACH ROW EXECUTE FUNCTION reject_deposit_requested_asset_mutation();

-- The API writes a durable intent only. Signing and broadcast are worker-only
-- transitions. NUMERIC has no typmod; raw_amount is the canonical fixed-point
-- string and is constrained to the same exact database value.
CREATE TABLE withdrawals (
    id UUID PRIMARY KEY,
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    chain_asset_id UUID NOT NULL,
    allowlist_revision BIGINT NOT NULL CHECK (allowlist_revision > 0),
    source VARCHAR(16) NOT NULL CHECK (source = 'treasury'),
    amount NUMERIC NOT NULL CHECK (
        amount > 0 AND amount::text NOT IN ('NaN', 'Infinity', '-Infinity')
    ),
    raw_amount TEXT NOT NULL CHECK (
        btrim(raw_amount) <> '' AND raw_amount = amount::text
    ),
    destination_type VARCHAR(32) NOT NULL CHECK (destination_type IN (
        'address', 'wallet_owner', 'token_account'
    )),
    destination_address TEXT NOT NULL CHECK (btrim(destination_address) <> ''),
    destination_tag BIGINT CHECK (destination_tag BETWEEN 0 AND 4294967295),
    destination_memo TEXT,
    fee_policy VARCHAR(16) NOT NULL CHECK (fee_policy IN ('slow', 'normal', 'fast')),
    status VARCHAR(16) NOT NULL DEFAULT 'queued' CHECK (status IN (
        'queued', 'signing', 'broadcast', 'confirming', 'confirmed', 'failed', 'cancelled'
    )),
    chain_transaction_id UUID,
    tx_hash TEXT,
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    max_attempts INTEGER NOT NULL DEFAULT 10 CHECK (max_attempts > 0),
    next_attempt_at TIMESTAMPTZ(6) DEFAULT CURRENT_TIMESTAMP,
    last_attempt_at TIMESTAMPTZ(6),
    lease_owner VARCHAR(255),
    lease_acquired_at TIMESTAMPTZ(6),
    lease_expires_at TIMESTAMPTZ(6),
    last_error TEXT,
    last_error_at TIMESTAMPTZ(6),
    failure_code VARCHAR(100),
    failure_message TEXT,
    failure_retryable BOOLEAN,
    requested_by VARCHAR(255) NOT NULL CHECK (btrim(requested_by) <> ''),
    broadcast_at TIMESTAMPTZ(6),
    completed_at TIMESTAMPTZ(6),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_withdrawals_id_blockchain UNIQUE (id, blockchain_id),
    CONSTRAINT fk_withdrawals_asset
        FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES chain_assets(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_withdrawals_allowlist
        FOREIGN KEY (blockchain_id, allowlist_revision)
        REFERENCES asset_allowlist_revisions(blockchain_id, revision)
        ON DELETE RESTRICT,
    CONSTRAINT fk_withdrawals_chain_transaction
        FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES chain_transactions(id, blockchain_id)
        MATCH SIMPLE
        ON DELETE RESTRICT,
    CONSTRAINT ck_withdrawals_attempts CHECK (attempt_count <= max_attempts),
    CONSTRAINT ck_withdrawals_queue CHECK (
        (status = 'queued' AND next_attempt_at IS NOT NULL) OR
        (status <> 'queued' AND next_attempt_at IS NULL)
    ),
    CONSTRAINT ck_withdrawals_lease CHECK (
        (
            status = 'signing' AND
            lease_owner IS NOT NULL AND btrim(lease_owner) <> '' AND
            lease_acquired_at IS NOT NULL AND
            lease_expires_at IS NOT NULL AND
            lease_expires_at > lease_acquired_at
        ) OR (
            status <> 'signing' AND
            lease_owner IS NULL AND
            lease_acquired_at IS NULL AND
            lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_withdrawals_broadcast CHECK (
        (
            status IN ('broadcast', 'confirming', 'confirmed') AND
            tx_hash IS NOT NULL AND btrim(tx_hash) <> '' AND
            broadcast_at IS NOT NULL
        ) OR status NOT IN ('broadcast', 'confirming', 'confirmed')
    ),
    CONSTRAINT ck_withdrawals_confirmation_link CHECK (
        (status IN ('confirming', 'confirmed') AND chain_transaction_id IS NOT NULL) OR
        status NOT IN ('confirming', 'confirmed')
    ),
    CONSTRAINT ck_withdrawals_prebroadcast CHECK (
        status NOT IN ('queued', 'signing', 'cancelled') OR
        (chain_transaction_id IS NULL AND tx_hash IS NULL AND broadcast_at IS NULL)
    ),
    CONSTRAINT ck_withdrawals_terminal CHECK (
        (status IN ('confirmed', 'failed', 'cancelled') AND completed_at IS NOT NULL) OR
        (status NOT IN ('confirmed', 'failed', 'cancelled') AND completed_at IS NULL)
    ),
    CONSTRAINT ck_withdrawals_error CHECK (
        (last_error IS NULL AND last_error_at IS NULL) OR
        (last_error IS NOT NULL AND btrim(last_error) <> '' AND last_error_at IS NOT NULL)
    ),
    CONSTRAINT ck_withdrawals_public_failure CHECK (
        (
            status = 'failed' AND
            failure_code IS NOT NULL AND btrim(failure_code) <> '' AND
            failure_message IS NOT NULL AND btrim(failure_message) <> '' AND
            failure_retryable IS NOT NULL
        ) OR (
            status <> 'failed' AND
            failure_code IS NULL AND failure_message IS NULL AND failure_retryable IS NULL
        )
    ),
    CHECK (destination_memo IS NULL OR btrim(destination_memo) <> ''),
    CHECK (last_attempt_at IS NULL OR last_attempt_at >= created_at),
    CHECK (last_error_at IS NULL OR last_error_at >= created_at),
    CHECK (broadcast_at IS NULL OR broadcast_at >= created_at),
    CHECK (completed_at IS NULL OR completed_at >= created_at),
    CHECK (updated_at >= created_at)
);

CREATE INDEX idx_withdrawals_project_listing
    ON withdrawals (project_id, created_at DESC, id DESC);
CREATE INDEX idx_withdrawals_ready
    ON withdrawals (next_attempt_at, created_at, id)
    WHERE status = 'queued';
CREATE INDEX idx_withdrawals_expired_lease
    ON withdrawals (lease_expires_at, id)
    WHERE status = 'signing';
CREATE INDEX idx_withdrawals_chain_transaction
    ON withdrawals (chain_transaction_id)
    WHERE chain_transaction_id IS NOT NULL;

CREATE FUNCTION validate_withdrawal_asset_and_amount()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    configured_model VARCHAR(32);
    configured_decimals INTEGER;
    configured_revision BIGINT;
    configured_state VARCHAR(32);
    configured_withdraw BOOLEAN;
    integer_part TEXT;
    fraction_part TEXT;
    significant_digits TEXT;
    first_nonzero INTEGER;
    adjusted_exponent INTEGER;
BEGIN
    SELECT asset.amount_model,
           asset.decimals,
           state.allowlist_revision,
           state.state,
           state.withdraw_enabled
      INTO configured_model,
           configured_decimals,
           configured_revision,
           configured_state,
           configured_withdraw
      FROM chain_assets asset
      JOIN chain_asset_states state
        ON state.chain_asset_id = asset.id
       AND state.blockchain_id = asset.blockchain_id
     WHERE asset.id = NEW.chain_asset_id
       AND asset.blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'withdrawal asset does not belong to requested blockchain'
            USING ERRCODE = '23503';
    END IF;
    IF configured_state <> 'active' OR NOT configured_withdraw THEN
        RAISE EXCEPTION 'withdrawal asset is not active for withdrawals'
            USING ERRCODE = '23514';
    END IF;
    IF configured_revision IS DISTINCT FROM NEW.allowlist_revision THEN
        RAISE EXCEPTION 'withdrawal allowlist revision is stale'
            USING ERRCODE = '23514';
    END IF;

    IF configured_model = 'atomic_integer' THEN
        IF trunc(NEW.amount * power(10::numeric, configured_decimals))
           IS DISTINCT FROM NEW.amount * power(10::numeric, configured_decimals) THEN
            RAISE EXCEPTION 'withdrawal amount exceeds asset decimal precision'
                USING ERRCODE = '23514';
        END IF;
    ELSIF configured_model = 'xrpl_decimal' THEN
        integer_part := split_part(NEW.raw_amount, '.', 1);
        fraction_part := CASE
            WHEN strpos(NEW.raw_amount, '.') > 0 THEN split_part(NEW.raw_amount, '.', 2)
            ELSE ''
        END;
        significant_digits := regexp_replace(
            rtrim(integer_part || fraction_part, '0'), '^0+', ''
        );
        IF length(significant_digits) = 0 OR length(significant_digits) > 16 THEN
            RAISE EXCEPTION 'XRPL issued amount exceeds canonical significant-digit range'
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
            RAISE EXCEPTION 'XRPL issued amount exceeds canonical exponent range'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported withdrawal amount model %', configured_model
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER withdrawals_asset_amount_guard
BEFORE INSERT ON withdrawals
FOR EACH ROW EXECUTE FUNCTION validate_withdrawal_asset_and_amount();

CREATE FUNCTION protect_withdrawal_identity_and_lifecycle()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
       NEW.source IS DISTINCT FROM OLD.source OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.destination_type IS DISTINCT FROM OLD.destination_type OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.destination_tag IS DISTINCT FROM OLD.destination_tag OR
       NEW.destination_memo IS DISTINCT FROM OLD.destination_memo OR
       NEW.fee_policy IS DISTINCT FROM OLD.fee_policy OR
       NEW.requested_by IS DISTINCT FROM OLD.requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'withdrawal command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status IN ('confirmed', 'failed', 'cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal withdrawal is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('signing', 'failed', 'cancelled')) OR
        (OLD.status = 'signing' AND NEW.status IN ('queued', 'broadcast', 'failed')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirming', 'confirmed', 'failed')) OR
        (OLD.status = 'confirming' AND NEW.status IN ('confirmed', 'failed'))
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER withdrawals_identity_lifecycle_guard
BEFORE UPDATE ON withdrawals
FOR EACH ROW EXECUTE FUNCTION protect_withdrawal_identity_and_lifecycle();

-- Visibility is many-to-many. A batched chain transaction can legitimately
-- contain effects for more than one project, so project_id does not belong on
-- the global chain_transactions envelope.
CREATE TABLE project_chain_transactions (
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
    chain_transaction_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    source VARCHAR(16) NOT NULL CHECK (source IN ('deposit', 'withdrawal', 'sweep', 'manual')),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (project_id, chain_transaction_id),
    CONSTRAINT fk_project_chain_transactions_transaction
        FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES chain_transactions(id, blockchain_id)
        ON DELETE RESTRICT
);

CREATE INDEX idx_project_chain_transactions_listing
    ON project_chain_transactions (project_id, created_at DESC, chain_transaction_id DESC);

CREATE FUNCTION reject_project_chain_transaction_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'project transaction visibility links are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER project_chain_transactions_immutable
BEFORE UPDATE OR DELETE ON project_chain_transactions
FOR EACH ROW EXECUTE FUNCTION reject_project_chain_transaction_mutation();

-- A command may attach its transaction and visibility link in either statement
-- order inside one database transaction. Validate the final committed state so
-- a confirming/confirmed withdrawal can never expose a different hash or a
-- transaction invisible to its owning project.
CREATE FUNCTION validate_withdrawal_confirmation_project_link()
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

CREATE CONSTRAINT TRIGGER withdrawals_confirmation_project_guard
AFTER INSERT OR UPDATE OF status, chain_transaction_id, tx_hash, blockchain_id, project_id
ON withdrawals
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION validate_withdrawal_confirmation_project_link();

COMMENT ON COLUMN withdrawals.amount IS
    'Positive exact requested amount stored as unbounded PostgreSQL NUMERIC.';
COMMENT ON COLUMN withdrawals.raw_amount IS
    'Canonical fixed-point string; API responses must serialize this value as JSON text.';
COMMENT ON TABLE project_chain_transactions IS
    'Project-scoped visibility projection for global protocol transactions.';

COMMIT;
