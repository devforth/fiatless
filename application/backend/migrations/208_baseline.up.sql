BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 208 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
    -- A payout's and a sweep's landings find their transaction by hash alone through a (network, hash) index, which
    -- only PostgreSQL 18's skip scan reads by the hash: an older server reads the whole index once a transaction.
    IF current_setting('server_version_num')::integer < 180000 THEN
        RAISE EXCEPTION 'this migration needs PostgreSQL 18 or newer, got %', current_setting('server_version')
            USING ERRCODE = '0A000',
                  HINT = 'It changed nothing. Upgrade the database server to PostgreSQL 18 or newer, record no version '
                      || 'with fiatless migrate force -1 and run the migration job again.';
    END IF;
END;
$guard$;

-- The v1 baseline: the tables versions 1 to 207 left, on PostgreSQL 19, with strings as text, times as timestamptz
-- and every CHECK and foreign key named for its rule. Functions, views and triggers are in definitions/, which
-- fiatless migrate applies after this file.

REVOKE USAGE ON SCHEMA public FROM PUBLIC;
GRANT USAGE ON SCHEMA public TO fiatless_runtime;
GRANT USAGE ON SCHEMA public TO fiatless_admin;

-- fiatless migrate's own record, made before this file runs.
GRANT SELECT ON public.schema_migrations TO fiatless_runtime;

CREATE TABLE public.admin_console_sessions (
    key text NOT NULL,
    value text NOT NULL,
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    CONSTRAINT admin_console_sessions_pkey PRIMARY KEY (key)
);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.admin_console_sessions TO fiatless_admin;

CREATE TABLE public.admin_roles (
    name text NOT NULL,
    label text NOT NULL,
    permissions jsonb NOT NULL DEFAULT '[]'::jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT admin_roles_pkey PRIMARY KEY (name),
    CONSTRAINT ck_admin_roles_label CHECK (btrim(label) <> ''),
    CONSTRAINT ck_admin_roles_label_length CHECK (char_length(label) <= 255),
    CONSTRAINT ck_admin_roles_name CHECK (name ~ '^[a-z][a-z0-9_]{1,63}$'),
    CONSTRAINT ck_admin_roles_permissions CHECK (
        jsonb_typeof(permissions) = 'array'
        AND jsonb_array_length(permissions) <= 500
        AND NOT jsonb_path_exists(permissions, 'strict $[*]?(@.type() != "string" || @ == "")'::jsonpath)
    )
);
COMMENT ON TABLE public.admin_roles IS
    'Console roles and the permission keys each holds. The key vocabulary is derived in '
    'admin-app/permissions.ts; `*` is every key. Editable by a security_admin from the console.';

GRANT SELECT, INSERT, UPDATE, DELETE ON public.admin_roles TO fiatless_admin;

CREATE TABLE public.admin_users (
    id uuid NOT NULL,
    email text NOT NULL,
    password_hash text NOT NULL,
    role text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    twofa_secret text,
    twofa_last_step bigint,
    password_change_required boolean NOT NULL DEFAULT false,
    first_password_expires_at timestamptz,
    CONSTRAINT admin_users_pkey PRIMARY KEY (id),
    CONSTRAINT admin_users_email_key UNIQUE (email),
    CONSTRAINT ck_admin_users_email_length CHECK (char_length(email) <= 255),
    CONSTRAINT fk_admin_users_role FOREIGN KEY (role)
        REFERENCES public.admin_roles (name) ON UPDATE CASCADE ON DELETE RESTRICT
);
COMMENT ON COLUMN public.admin_users.role IS
    'The admin_roles row this account holds; the grants behind the name are data, in '
    'admin_roles.permissions.';
COMMENT ON COLUMN public.admin_users.twofa_secret IS
    'TOTP secret of the console second factor; NULL sets one up at the next sign-in. Read by '
    'fiatless_admin only.';
COMMENT ON COLUMN public.admin_users.twofa_last_step IS
    'Last TOTP time step (unix time / 30 s) a sign-in accepted; a code at or below it is a '
    'replay. Read by fiatless_admin only.';
COMMENT ON COLUMN public.admin_users.password_change_required IS
    'True while the account holds the password the console created it with at its first start; '
    'that password only sets a new one.';
COMMENT ON COLUMN public.admin_users.first_password_expires_at IS
    'When the password the console printed at its first start stops signing in; NULL for a '
    'password nobody printed.';

GRANT SELECT, INSERT, UPDATE, DELETE ON public.admin_users TO fiatless_admin;

CREATE TABLE public.agent_sessions (
    id uuid NOT NULL,
    title text NOT NULL,
    asker_id uuid NOT NULL,
    last_active_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT agent_sessions_pkey PRIMARY KEY (id),
    CONSTRAINT ck_agent_sessions_title_length CHECK (char_length(title) <= 255)
);

CREATE INDEX idx_agent_sessions_asker ON public.agent_sessions (asker_id, last_active_at DESC);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.agent_sessions TO fiatless_admin;

CREATE TABLE public.agent_turns (
    id uuid NOT NULL,
    session_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    prompt text NOT NULL DEFAULT '',
    response text NOT NULL DEFAULT '',
    CONSTRAINT agent_turns_pkey PRIMARY KEY (id),
    CONSTRAINT fk_agent_turns_session FOREIGN KEY (session_id)
        REFERENCES public.agent_sessions (id) ON DELETE CASCADE
);

CREATE INDEX idx_agent_turns_session ON public.agent_turns (session_id, created_at);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.agent_turns TO fiatless_admin;

CREATE TABLE public.coins (
    id uuid NOT NULL,
    code text NOT NULL,
    name text NOT NULL,
    symbol text NOT NULL,
    logo_url text,
    rate_sources jsonb,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT coins_pkey PRIMARY KEY (id),
    CONSTRAINT coins_code_key UNIQUE (code),
    CONSTRAINT ck_coins_code_length CHECK (char_length(code) <= 100),
    CONSTRAINT ck_coins_name_length CHECK (char_length(name) <= 255),
    CONSTRAINT ck_coins_symbol_length CHECK (char_length(symbol) <= 50)
);

CREATE UNIQUE INDEX uq_coins_lower_code ON public.coins (lower(code));

GRANT SELECT, INSERT, UPDATE, DELETE ON public.coins TO fiatless_runtime;
GRANT SELECT ON public.coins TO fiatless_admin;

CREATE TABLE public.chains (
    id uuid NOT NULL,
    code text NOT NULL,
    name text NOT NULL,
    symbol text NOT NULL,
    native_coin_id uuid NOT NULL,
    logo_url text,
    is_active boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT chains_pkey PRIMARY KEY (id),
    CONSTRAINT chains_code_key UNIQUE (code),
    CONSTRAINT ck_chains_code_length CHECK (char_length(code) <= 100),
    CONSTRAINT ck_chains_name_length CHECK (char_length(name) <= 255),
    CONSTRAINT ck_chains_symbol_length CHECK (char_length(symbol) <= 50),
    CONSTRAINT fk_chains_native_coin FOREIGN KEY (native_coin_id) REFERENCES public.coins (id)
);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.chains TO fiatless_runtime;
GRANT SELECT ON public.chains TO fiatless_admin;

CREATE TABLE public.blockchains (
    id uuid NOT NULL,
    chain_id uuid NOT NULL,
    name text NOT NULL,
    symbol text NOT NULL,
    network text NOT NULL,
    explorer_url text,
    meta jsonb,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT blockchains_pkey PRIMARY KEY (id),
    CONSTRAINT ck_blockchains_name_length CHECK (char_length(name) <= 255),
    CONSTRAINT ck_blockchains_network_length CHECK (char_length(network) <= 50),
    CONSTRAINT ck_blockchains_symbol_length CHECK (char_length(symbol) <= 50),
    CONSTRAINT fk_blockchains_chain FOREIGN KEY (chain_id) REFERENCES public.chains (id)
);

CREATE UNIQUE INDEX uq_blockchains_chain_network ON public.blockchains (chain_id, network);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.blockchains TO fiatless_runtime;
GRANT SELECT ON public.blockchains TO fiatless_admin;

CREATE TABLE public.asset_allowlist_revisions (
    blockchain_id uuid NOT NULL,
    revision bigint NOT NULL,
    manifest jsonb NOT NULL,
    content_hash text NOT NULL,
    created_by text NOT NULL,
    activated_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT asset_allowlist_revisions_pkey PRIMARY KEY (blockchain_id, revision),
    CONSTRAINT asset_allowlist_revisions_blockchain_id_content_hash_key UNIQUE (blockchain_id, content_hash),
    CONSTRAINT ck_asset_allowlist_revisions_content_hash_not_blank CHECK (btrim(content_hash) <> ''),
    CONSTRAINT ck_asset_allowlist_revisions_created_by_not_blank CHECK (btrim(created_by) <> ''),
    CONSTRAINT ck_asset_allowlist_revisions_manifest_array CHECK (jsonb_typeof(manifest) = 'array'),
    CONSTRAINT ck_asset_allowlist_revisions_revision_positive CHECK (revision > 0),
    CONSTRAINT fk_asset_allowlist_revisions_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT
);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.asset_allowlist_revisions TO fiatless_runtime;

CREATE TABLE public.audit_events (
    id uuid NOT NULL,
    actor_type text NOT NULL,
    actor_id text NOT NULL,
    action text NOT NULL,
    target_type text NOT NULL,
    target_id text NOT NULL,
    request_id text,
    source_ip inet,
    user_agent text,
    before_state jsonb,
    after_state jsonb,
    metadata jsonb NOT NULL DEFAULT '{}'::jsonb,
    occurred_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT audit_events_pkey PRIMARY KEY (id),
    CONSTRAINT ck_audit_events_action_not_blank CHECK (btrim(action) <> ''),
    CONSTRAINT ck_audit_events_actor_id_not_blank CHECK (btrim(actor_id) <> ''),
    CONSTRAINT ck_audit_events_actor_type CHECK (actor_type IN ('admin_user', 'system', 'worker')),
    CONSTRAINT ck_audit_events_after CHECK (after_state IS NULL OR jsonb_typeof(after_state) = 'object'),
    CONSTRAINT ck_audit_events_before CHECK (before_state IS NULL OR jsonb_typeof(before_state) = 'object'),
    CONSTRAINT ck_audit_events_metadata_object CHECK (jsonb_typeof(metadata) = 'object'),
    CONSTRAINT ck_audit_events_request_id CHECK (request_id IS NULL OR btrim(request_id) <> ''),
    CONSTRAINT ck_audit_events_target_id_length CHECK (char_length(target_id) <= 255),
    CONSTRAINT ck_audit_events_target_id_not_blank CHECK (btrim(target_id) <> ''),
    CONSTRAINT ck_audit_events_target_type_not_blank CHECK (btrim(target_type) <> '')
);

CREATE INDEX idx_audit_events_request ON public.audit_events (request_id)
    WHERE request_id IS NOT NULL;
CREATE INDEX idx_audit_events_target_time ON public.audit_events (target_type, target_id, occurred_at DESC);
CREATE INDEX idx_audit_events_time ON public.audit_events (occurred_at DESC, id);

GRANT SELECT, INSERT ON public.audit_events TO fiatless_runtime;
GRANT SELECT, INSERT ON public.audit_events TO fiatless_admin;

CREATE TABLE public.chain_assets (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    asset_key text NOT NULL,
    standard text NOT NULL,
    amount_model text NOT NULL,
    decimals integer,
    identity jsonb NOT NULL,
    registered_revision bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    coin_id uuid NOT NULL,
    state text NOT NULL,
    reason_code text,
    deposit_enabled boolean NOT NULL DEFAULT false,
    withdraw_enabled boolean NOT NULL DEFAULT false,
    verified_position bigint,
    verification jsonb NOT NULL DEFAULT '{}'::jsonb,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT chain_assets_pkey PRIMARY KEY (id),
    CONSTRAINT uq_chain_assets_blockchain_key UNIQUE (blockchain_id, asset_key),
    CONSTRAINT uq_chain_assets_id_blockchain UNIQUE (id, blockchain_id),
    CONSTRAINT ck_chain_assets_amount_model CHECK (
        (amount_model = 'atomic_integer' AND decimals IS NOT NULL)
        OR (amount_model = 'xrpl_decimal' AND decimals IS NULL)
    ),
    CONSTRAINT ck_chain_assets_amount_model_known CHECK (amount_model IN ('atomic_integer', 'xrpl_decimal')),
    CONSTRAINT ck_chain_assets_asset_key_not_blank CHECK (btrim(asset_key) <> ''),
    CONSTRAINT ck_chain_assets_capabilities CHECK (state = 'active' OR (NOT deposit_enabled AND NOT withdraw_enabled)),
    CONSTRAINT ck_chain_assets_decimals_range CHECK (decimals BETWEEN 0 AND 255),
    CONSTRAINT ck_chain_assets_identity_object CHECK (jsonb_typeof(identity) = 'object'),
    CONSTRAINT ck_chain_assets_native_key CHECK (standard <> 'native' OR asset_key = 'native'),
    CONSTRAINT ck_chain_assets_reason CHECK (
        (state = 'active' AND reason_code IS NULL)
        OR (state <> 'active' AND reason_code IS NOT NULL AND btrim(reason_code) <> '')
    ),
    CONSTRAINT ck_chain_assets_standard CHECK (
        standard IN (
            'native', 'evm_erc20', 'tron_trc10', 'tron_trc20', 'solana_spl', 'solana_token_2022',
            'xrpl_issued'
        )
    ),
    CONSTRAINT ck_chain_assets_state CHECK (state IN ('pending_validation', 'pending_backfill', 'active', 'quarantined', 'rejected')),
    CONSTRAINT ck_chain_assets_updated_not_before_created CHECK (updated_at >= created_at),
    CONSTRAINT ck_chain_assets_verification CHECK (state <> 'active' OR verified_position IS NOT NULL),
    CONSTRAINT ck_chain_assets_verification_object CHECK (jsonb_typeof(verification) = 'object'),
    CONSTRAINT ck_chain_assets_verified_position_not_negative CHECK (verified_position >= 0),
    CONSTRAINT fk_chain_assets_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT,
    CONSTRAINT fk_chain_assets_coin FOREIGN KEY (coin_id)
        REFERENCES public.coins (id) ON DELETE RESTRICT,
    CONSTRAINT fk_chain_assets_registered_revision FOREIGN KEY (blockchain_id, registered_revision)
        REFERENCES public.asset_allowlist_revisions (blockchain_id, revision) ON DELETE RESTRICT
);

CREATE INDEX idx_chain_assets_coin ON public.chain_assets (coin_id, blockchain_id, id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.chain_assets TO fiatless_runtime;

CREATE TABLE public.chain_blocks (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    "position" bigint NOT NULL,
    block_hash text NOT NULL,
    parent_hash text NOT NULL,
    block_time timestamptz NOT NULL,
    status text NOT NULL,
    metadata jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT chain_blocks_pkey PRIMARY KEY (id),
    CONSTRAINT uq_chain_blocks_id_blockchain UNIQUE (id, blockchain_id),
    CONSTRAINT ck_chain_blocks_hash CHECK (btrim(block_hash) <> ''),
    CONSTRAINT ck_chain_blocks_metadata_object CHECK (jsonb_typeof(metadata) = 'object'),
    CONSTRAINT ck_chain_blocks_position_not_negative CHECK ("position" >= 0),
    CONSTRAINT ck_chain_blocks_status CHECK (status IN ('canonical', 'orphaned')),
    CONSTRAINT fk_chain_blocks_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT
);

CREATE INDEX idx_chain_blocks_parent_hash ON public.chain_blocks (blockchain_id, parent_hash);
CREATE UNIQUE INDEX uq_chain_blocks_canonical_position ON public.chain_blocks (blockchain_id, "position")
    WHERE status = 'canonical';
CREATE UNIQUE INDEX uq_chain_blocks_hashed_identity ON public.chain_blocks (blockchain_id, "position", block_hash)
    WHERE block_hash IS NOT NULL;

GRANT SELECT, INSERT, UPDATE, DELETE ON public.chain_blocks TO fiatless_runtime;

CREATE TABLE public.confirmation_policies (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    version bigint NOT NULL,
    required_confirmation_count bigint NOT NULL,
    created_by text NOT NULL,
    change_reason text NOT NULL,
    activated_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT confirmation_policies_pkey PRIMARY KEY (id, version),
    CONSTRAINT uq_confirmation_policies_chain_version UNIQUE (id, version, blockchain_id),
    CONSTRAINT ck_confirmation_policies_activated_not_before_created CHECK (activated_at >= created_at),
    CONSTRAINT ck_confirmation_policies_change_reason_not_blank CHECK (btrim(change_reason) <> ''),
    CONSTRAINT ck_confirmation_policies_configuration CHECK (required_confirmation_count > 0),
    CONSTRAINT ck_confirmation_policies_created_by_not_blank CHECK (btrim(created_by) <> ''),
    CONSTRAINT ck_confirmation_policies_version_positive CHECK (version > 0),
    CONSTRAINT fk_confirmation_policies_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT
);

CREATE INDEX idx_confirmation_policies_chain_activation ON public.confirmation_policies (blockchain_id, activated_at DESC, version DESC);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.confirmation_policies TO fiatless_runtime;
GRANT SELECT ON public.confirmation_policies TO fiatless_admin;

CREATE TABLE public.chain_transactions (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    tx_hash text NOT NULL,
    inclusion_block_id uuid,
    inclusion_position bigint,
    inclusion_block_hash text,
    state text NOT NULL,
    effective_policy_id uuid NOT NULL,
    effective_policy_version bigint NOT NULL,
    required_confirmation_count bigint NOT NULL,
    current_confirmation_count bigint NOT NULL,
    remaining_confirmation_count bigint,
    progress_percent smallint,
    required_position bigint,
    processed_position bigint,
    confirmation_calculated_at timestamptz NOT NULL,
    scanner_stale boolean NOT NULL DEFAULT true,
    scanner_lag bigint,
    fee numeric,
    raw_fee text,
    sender_address text,
    recipient_address text,
    confirmed_at timestamptz,
    reverted_at timestamptz,
    metadata jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    succeeded boolean,
    canonicality_generation bigint NOT NULL DEFAULT 0,
    CONSTRAINT chain_transactions_pkey PRIMARY KEY (id),
    CONSTRAINT uq_chain_transactions_chain_hash UNIQUE (blockchain_id, tx_hash),
    CONSTRAINT uq_chain_transactions_id_blockchain UNIQUE (id, blockchain_id),
    CONSTRAINT ck_chain_transactions_addresses CHECK (
        (sender_address IS NULL OR btrim(sender_address) <> '')
        AND (recipient_address IS NULL OR btrim(recipient_address) <> '')
    ),
    CONSTRAINT ck_chain_transactions_calculated_not_before_created CHECK (confirmation_calculated_at >= created_at),
    CONSTRAINT ck_chain_transactions_calculation_shape CHECK (
        current_confirmation_count >= 0
        AND remaining_confirmation_count IS NOT NULL
        AND remaining_confirmation_count >= 0
        AND progress_percent IS NOT NULL
        AND progress_percent BETWEEN 0
        AND 100
        AND (
            (
                current_confirmation_count < required_confirmation_count
                AND remaining_confirmation_count = (required_confirmation_count - current_confirmation_count)
            )
            OR (
                current_confirmation_count >= required_confirmation_count
                AND remaining_confirmation_count = 0
            )
        )
        AND (progress_percent)::numeric = LEAST((100)::numeric, floor(((current_confirmation_count)::numeric * (100)::numeric) / (NULLIF(required_confirmation_count, 0))::numeric))
        AND (
            (state = 'reverted' AND required_position IS NULL)
            OR (
                state <> 'reverted'
                AND (
                    (inclusion_position IS NULL AND required_position IS NULL)
                    OR (
                        inclusion_position IS NOT NULL
                        AND required_position = ((inclusion_position + required_confirmation_count) - 1)
                    )
                )
            )
        )
    ),
    CONSTRAINT ck_chain_transactions_canonicality_generation_not_negative CHECK (canonicality_generation >= 0),
    CONSTRAINT ck_chain_transactions_confirmation_state CHECK (
        (state IN ('detected', 'reverted') AND current_confirmation_count = 0)
        OR (
            state = 'confirming'
            AND current_confirmation_count > 0
            AND current_confirmation_count < required_confirmation_count
        )
        OR (state = 'confirmed' AND current_confirmation_count >= required_confirmation_count)
    ),
    CONSTRAINT ck_chain_transactions_confirmed_not_before_created CHECK (confirmed_at IS NULL OR confirmed_at >= created_at),
    CONSTRAINT ck_chain_transactions_fee CHECK (
        (fee IS NULL AND raw_fee IS NULL)
        OR (
            fee IS NOT NULL
            AND fee >= (0)::numeric
            AND (fee)::text NOT IN ('NaN', 'Infinity', '-Infinity')
            AND raw_fee IS NOT NULL
            AND btrim(raw_fee) <> ''
        )
    ),
    CONSTRAINT ck_chain_transactions_included_state CHECK (state NOT IN ('confirming', 'confirmed') OR inclusion_position IS NOT NULL),
    CONSTRAINT ck_chain_transactions_inclusion CHECK (
        (
            state = 'reverted'
            AND inclusion_block_id IS NULL
            AND inclusion_position IS NULL
            AND inclusion_block_hash IS NULL
        )
        OR (
            state <> 'reverted'
            AND (
                inclusion_block_id IS NULL
                OR (inclusion_position IS NOT NULL AND inclusion_block_hash IS NOT NULL)
            )
        )
    ),
    CONSTRAINT ck_chain_transactions_inclusion_position_not_negative CHECK (inclusion_position >= 0),
    CONSTRAINT ck_chain_transactions_metadata_object CHECK (jsonb_typeof(metadata) = 'object'),
    CONSTRAINT ck_chain_transactions_processed_position_not_negative CHECK (processed_position >= 0),
    CONSTRAINT ck_chain_transactions_required_position_not_negative CHECK (required_position >= 0),
    CONSTRAINT ck_chain_transactions_reverted_not_before_created CHECK (reverted_at IS NULL OR reverted_at >= created_at),
    CONSTRAINT ck_chain_transactions_scanner_lag_not_negative CHECK (scanner_lag >= 0),
    CONSTRAINT ck_chain_transactions_snapshot CHECK (required_confirmation_count > 0),
    CONSTRAINT ck_chain_transactions_state CHECK (state IN ('detected', 'confirming', 'confirmed', 'reverted')),
    CONSTRAINT ck_chain_transactions_state_timestamps CHECK (
        (state IN ('detected', 'confirming') AND confirmed_at IS NULL AND reverted_at IS NULL)
        OR (state = 'confirmed' AND confirmed_at IS NOT NULL AND reverted_at IS NULL)
        OR (
            state = 'reverted'
            AND reverted_at IS NOT NULL
            AND (confirmed_at IS NULL OR reverted_at >= confirmed_at)
        )
    ),
    CONSTRAINT ck_chain_transactions_tx_hash_not_blank CHECK (btrim(tx_hash) <> ''),
    CONSTRAINT ck_chain_transactions_updated_not_before_created CHECK (updated_at >= created_at),
    CONSTRAINT fk_chain_transactions_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT,
    CONSTRAINT fk_chain_transactions_inclusion_block FOREIGN KEY (inclusion_block_id, blockchain_id)
        REFERENCES public.chain_blocks (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_chain_transactions_policy FOREIGN KEY (effective_policy_id, effective_policy_version, blockchain_id)
        REFERENCES public.confirmation_policies (id, version, blockchain_id) ON DELETE RESTRICT
);
COMMENT ON COLUMN public.chain_transactions.scanner_stale IS
    'True when confirmation progress was calculated from an out-of-date scanner checkpoint.';
COMMENT ON COLUMN public.chain_transactions.fee IS
    'Exact transaction fee stored as unbounded PostgreSQL NUMERIC (no typmod).';
COMMENT ON COLUMN public.chain_transactions.raw_fee IS
    'Canonical fee representation received from the chain before normalization.';
COMMENT ON COLUMN public.chain_transactions.succeeded IS
    'Nullable receipt-proven protocol execution outcome; a known value is immutable.';
COMMENT ON COLUMN public.chain_transactions.canonicality_generation IS
    'Database-owned count of transitions into confirmed or reverted; used for transaction-global '
    'exactly-once canonicality events even when block hashes repeat.';

CREATE INDEX idx_chain_transactions_confirmed ON public.chain_transactions (blockchain_id, confirmed_at)
    WHERE state = 'confirmed';
CREATE INDEX idx_chain_transactions_inclusion_block ON public.chain_transactions (inclusion_block_id)
    WHERE inclusion_block_id IS NOT NULL;
CREATE INDEX idx_chain_transactions_pending_by_age ON public.chain_transactions (blockchain_id, created_at, id)
    WHERE state IN ('detected', 'confirming');
CREATE INDEX idx_chain_transactions_policy ON public.chain_transactions (effective_policy_id, effective_policy_version, blockchain_id);
CREATE INDEX idx_chain_transactions_position_by_state ON public.chain_transactions (blockchain_id, state, inclusion_position);
CREATE INDEX idx_chain_transactions_stale_scanner ON public.chain_transactions (blockchain_id, confirmation_calculated_at, id)
    WHERE scanner_stale;
CREATE INDEX idx_chain_transactions_state ON public.chain_transactions (blockchain_id, state, updated_at, id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.chain_transactions TO fiatless_runtime;
GRANT SELECT ON public.chain_transactions TO fiatless_admin;

CREATE TABLE public.wallet_meta (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    last_index integer NOT NULL DEFAULT 0,
    history_sync_status text NOT NULL DEFAULT 'pending',
    history_sync_failure_code text,
    history_sync_failure_message text,
    history_sync_completed_at timestamptz,
    history_enrollment_attempts integer NOT NULL DEFAULT 0,
    CONSTRAINT wallet_meta_pkey PRIMARY KEY (id),
    CONSTRAINT ck_wallet_meta_history_enrollment_attempts CHECK (history_enrollment_attempts >= 0),
    CONSTRAINT ck_wallet_meta_history_result CHECK (
        (
            history_sync_status = 'failed'
            AND history_sync_failure_code IS NOT NULL
            AND btrim(history_sync_failure_code) <> ''
            AND history_sync_failure_message IS NOT NULL
            AND btrim(history_sync_failure_message) <> ''
            AND history_sync_completed_at IS NULL
        )
        OR (
            history_sync_status = 'completed'
            AND history_sync_failure_code IS NULL
            AND history_sync_failure_message IS NULL
            AND history_sync_completed_at IS NOT NULL
        )
        OR (
            history_sync_status IN ('pending', 'running')
            AND history_sync_failure_code IS NULL
            AND history_sync_failure_message IS NULL
            AND history_sync_completed_at IS NULL
        )
    ),
    CONSTRAINT ck_wallet_meta_history_sync_status CHECK (history_sync_status IN ('pending', 'running', 'completed', 'failed')),
    CONSTRAINT fk_wallet_meta_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id)
);

CREATE UNIQUE INDEX uq_wallet_meta_blockchain ON public.wallet_meta (blockchain_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.wallet_meta TO fiatless_runtime;
GRANT SELECT ON public.wallet_meta TO fiatless_admin;

CREATE TABLE public.wallets (
    id uuid NOT NULL,
    address text NOT NULL,
    meta_id uuid NOT NULL,
    derivation_index integer NOT NULL,
    derivation_path text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT wallets_pkey PRIMARY KEY (id),
    CONSTRAINT fk_wallets_meta FOREIGN KEY (meta_id) REFERENCES public.wallet_meta (id)
);

CREATE INDEX idx_wallets_address ON public.wallets (address);
CREATE INDEX idx_wallets_lower_address ON public.wallets (lower(address));
CREATE INDEX idx_wallets_lower_btrim_address ON public.wallets (lower(btrim(address)));
CREATE UNIQUE INDEX uq_wallets_meta_address ON public.wallets (meta_id, address);
CREATE UNIQUE INDEX uq_wallets_meta_index ON public.wallets (meta_id, derivation_index);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.wallets TO fiatless_runtime;
GRANT SELECT ON public.wallets TO fiatless_admin;

CREATE TABLE public.deposit_wallets (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    wallet_id uuid NOT NULL,
    external_id text NOT NULL,
    actual_address_type text NOT NULL,
    address text NOT NULL,
    status text NOT NULL DEFAULT 'active',
    history_sync_status text NOT NULL DEFAULT 'pending',
    history_sync_failure_code text,
    history_sync_failure_message text,
    history_sync_completed_at timestamptz,
    requested_by text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    history_enrollment_attempts integer NOT NULL DEFAULT 0,
    history_floor_position bigint,
    accepts_all_assets boolean NOT NULL DEFAULT false,
    CONSTRAINT deposit_wallets_pkey PRIMARY KEY (id),
    CONSTRAINT deposit_wallets_wallet_id_key UNIQUE (wallet_id),
    CONSTRAINT uq_deposit_wallets_id_blockchain UNIQUE (id, blockchain_id),
    CONSTRAINT uq_deposit_wallets_network_external UNIQUE (blockchain_id, external_id),
    CONSTRAINT ck_deposit_wallets_allocation CHECK (btrim(address) <> '' AND btrim(actual_address_type) <> ''),
    CONSTRAINT ck_deposit_wallets_external_id_length CHECK (char_length(external_id) <= 255),
    CONSTRAINT ck_deposit_wallets_external_id_not_blank CHECK (btrim(external_id) <> ''),
    CONSTRAINT ck_deposit_wallets_history_enrollment_attempts CHECK (history_enrollment_attempts >= 0),
    CONSTRAINT ck_deposit_wallets_history_floor_position CHECK (history_floor_position IS NULL OR history_floor_position >= 0),
    CONSTRAINT ck_deposit_wallets_history_result CHECK (
        (
            history_sync_status = 'failed'
            AND history_sync_failure_code IS NOT NULL
            AND btrim(history_sync_failure_code) <> ''
            AND history_sync_failure_message IS NOT NULL
            AND btrim(history_sync_failure_message) <> ''
            AND history_sync_completed_at IS NULL
        )
        OR (
            history_sync_status = 'completed'
            AND history_sync_failure_code IS NULL
            AND history_sync_failure_message IS NULL
            AND history_sync_completed_at IS NOT NULL
        )
        OR (
            history_sync_status IN ('pending', 'running')
            AND history_sync_failure_code IS NULL
            AND history_sync_failure_message IS NULL
            AND history_sync_completed_at IS NULL
        )
    ),
    CONSTRAINT ck_deposit_wallets_history_sync_completed_not_before_created CHECK (history_sync_completed_at IS NULL OR history_sync_completed_at >= created_at),
    CONSTRAINT ck_deposit_wallets_history_sync_status CHECK (history_sync_status IN ('pending', 'running', 'completed', 'failed')),
    CONSTRAINT ck_deposit_wallets_requested_by_not_blank CHECK (btrim(requested_by) <> ''),
    CONSTRAINT ck_deposit_wallets_status CHECK (status = 'active'),
    CONSTRAINT ck_deposit_wallets_updated_not_before_created CHECK (updated_at >= created_at),
    CONSTRAINT fk_deposit_wallets_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT,
    CONSTRAINT fk_deposit_wallets_wallet FOREIGN KEY (wallet_id)
        REFERENCES public.wallets (id) ON DELETE RESTRICT
);
COMMENT ON COLUMN public.deposit_wallets.history_enrollment_attempts IS
    'Consecutive failed pre-cutover history enrollment attempts. Leading sort key of the '
    'enrollment scan; reset by the failed transition and by a successful enrollment.';
COMMENT ON COLUMN public.deposit_wallets.history_floor_position IS
    'The oldest chain position this wallet''s history must cover, or NULL when no trustworthy '
    'floor exists. Set from the observed checkpoint when THIS deployment allocated the address, '
    'because nothing can predate the address''s own creation. Left NULL for a wallet enrolled '
    'from an address that already existed: a newest-first pager cannot distinguish "no older '
    'history" from "index does not reach that far", so certifying such a walk requires a '
    'provider retention contract rather than the provider''s own short page.';
ALTER TABLE ONLY public.deposit_wallets ALTER COLUMN blockchain_id SET (n_distinct=1);

CREATE INDEX idx_deposit_wallets_address ON public.deposit_wallets (address);
CREATE INDEX idx_deposit_wallets_all_assets ON public.deposit_wallets (blockchain_id, id)
    WHERE accepts_all_assets;
CREATE INDEX idx_deposit_wallets_history_enrollment ON public.deposit_wallets (blockchain_id, history_enrollment_attempts, created_at, id)
    WHERE status = 'active' AND history_sync_status = 'pending';
CREATE INDEX idx_deposit_wallets_listing ON public.deposit_wallets (created_at DESC, id DESC);
CREATE INDEX idx_deposit_wallets_lower_address ON public.deposit_wallets (lower(address));
CREATE INDEX idx_deposit_wallets_owed ON public.deposit_wallets (blockchain_id, created_at)
    WHERE status IN ('queued', 'allocating');

GRANT SELECT, INSERT, UPDATE, DELETE ON public.deposit_wallets TO fiatless_runtime;
GRANT SELECT ON public.deposit_wallets TO fiatless_admin;

CREATE TABLE public.withdrawals (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    amount numeric NOT NULL,
    destination_type text NOT NULL,
    destination_address text NOT NULL,
    destination_tag bigint,
    fee_policy text NOT NULL,
    status text NOT NULL DEFAULT 'queued',
    chain_transaction_id uuid,
    tx_hash text,
    attempt_count integer NOT NULL DEFAULT 0,
    max_attempts integer NOT NULL DEFAULT 10,
    next_attempt_at timestamptz DEFAULT CURRENT_TIMESTAMP,
    last_attempt_at timestamptz,
    lease_owner text,
    lease_acquired_at timestamptz,
    lease_expires_at timestamptz,
    last_error text,
    last_error_at timestamptz,
    failure_code text,
    failure_message text,
    requested_by text NOT NULL,
    broadcast_at timestamptz,
    completed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    lease_fencing_token bigint NOT NULL DEFAULT 0,
    external_id text,
    kind text NOT NULL DEFAULT 'payout',
    source_wallet_id uuid,
    source_address text,
    max_fee_atomic numeric,
    after_withdrawal_id uuid,
    approval_reason text,
    approved_by text,
    approved_at timestamptz,
    usd_value numeric,
    CONSTRAINT withdrawals_pkey PRIMARY KEY (id),
    CONSTRAINT uq_withdrawals_external_id UNIQUE (external_id),
    CONSTRAINT ck_withdrawals_amount_positive CHECK (amount > (0)::numeric AND (amount)::text NOT IN ('NaN', 'Infinity', '-Infinity')),
    CONSTRAINT ck_withdrawals_approval CHECK (
        (approval_reason IS NULL OR (kind = 'payout' AND btrim(approval_reason) <> ''))
        AND (
            status <> 'needs_approval'
            OR (
                approval_reason IS NOT NULL
                AND attempt_count = 0
                AND chain_transaction_id IS NULL
                AND tx_hash IS NULL
                AND broadcast_at IS NULL
            )
        )
        AND (
            (approved_by IS NULL AND approved_at IS NULL)
            OR (
                approved_by IS NOT NULL
                AND approved_at IS NOT NULL
                AND approval_reason IS NOT NULL
                AND btrim(approved_by) <> ''
                AND approved_at >= created_at
                AND status <> 'needs_approval'
            )
        )
    ),
    CONSTRAINT ck_withdrawals_attempt_count_not_negative CHECK (attempt_count >= 0),
    CONSTRAINT ck_withdrawals_attempts CHECK (attempt_count <= max_attempts),
    CONSTRAINT ck_withdrawals_broadcast CHECK (
        (
            status IN ('broadcast', 'confirming', 'confirmed')
            AND tx_hash IS NOT NULL
            AND btrim(tx_hash) <> ''
            AND broadcast_at IS NOT NULL
        )
        OR status NOT IN ('broadcast', 'confirming', 'confirmed')
    ),
    CONSTRAINT ck_withdrawals_broadcast_not_before_created CHECK (broadcast_at IS NULL OR broadcast_at >= created_at),
    CONSTRAINT ck_withdrawals_completed_not_before_created CHECK (completed_at IS NULL OR completed_at >= created_at),
    CONSTRAINT ck_withdrawals_confirmation_link CHECK (
        (status IN ('confirming', 'confirmed') AND chain_transaction_id IS NOT NULL)
        OR status NOT IN ('confirming', 'confirmed')
    ),
    CONSTRAINT ck_withdrawals_destination_address_not_blank CHECK (btrim(destination_address) <> ''),
    CONSTRAINT ck_withdrawals_destination_tag_range CHECK (destination_tag BETWEEN 0 AND 4294967295),
    CONSTRAINT ck_withdrawals_destination_type CHECK (destination_type IN ('address', 'wallet_owner')),
    CONSTRAINT ck_withdrawals_error CHECK (
        (last_error IS NULL AND last_error_at IS NULL)
        OR (last_error IS NOT NULL AND btrim(last_error) <> '' AND last_error_at IS NOT NULL)
    ),
    CONSTRAINT ck_withdrawals_external_id_length CHECK (char_length(external_id) <= 255),
    CONSTRAINT ck_withdrawals_external_id_not_blank CHECK (btrim(external_id) <> ''),
    CONSTRAINT ck_withdrawals_fee_policy CHECK (fee_policy IN ('slow', 'normal', 'fast')),
    CONSTRAINT ck_withdrawals_kind CHECK (kind IN ('payout', 'sweep', 'gas_top_up')),
    CONSTRAINT ck_withdrawals_kind_shape CHECK (
        (
            kind = 'payout'
            AND source_wallet_id IS NULL
            AND source_address IS NULL
            AND max_fee_atomic IS NULL
            AND after_withdrawal_id IS NULL
        )
        OR (
            kind = 'sweep'
            AND source_wallet_id IS NOT NULL
            AND source_address IS NOT NULL
            AND max_fee_atomic IS NOT NULL
            AND external_id IS NULL
        )
        OR (
            kind = 'gas_top_up'
            AND source_wallet_id IS NULL
            AND source_address IS NULL
            AND max_fee_atomic IS NULL
            AND after_withdrawal_id IS NULL
            AND external_id IS NULL
        )
    ),
    CONSTRAINT ck_withdrawals_last_attempt_not_before_created CHECK (last_attempt_at IS NULL OR last_attempt_at >= created_at),
    CONSTRAINT ck_withdrawals_last_error_not_before_created CHECK (last_error_at IS NULL OR last_error_at >= created_at),
    CONSTRAINT ck_withdrawals_lease CHECK (
        (
            status = 'signing'
            AND lease_owner IS NOT NULL
            AND btrim(lease_owner) <> ''
            AND lease_acquired_at IS NOT NULL
            AND lease_expires_at IS NOT NULL
            AND lease_expires_at > lease_acquired_at
        )
        OR (
            status <> 'signing'
            AND lease_owner IS NULL
            AND lease_acquired_at IS NULL
            AND lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_withdrawals_lease_fencing_token CHECK (lease_fencing_token >= 0 AND (status <> 'signing' OR lease_fencing_token > 0)),
    CONSTRAINT ck_withdrawals_max_attempts_positive CHECK (max_attempts > 0),
    CONSTRAINT ck_withdrawals_max_fee_atomic CHECK (
        max_fee_atomic IS NULL
        OR (
            max_fee_atomic > (0)::numeric
            AND max_fee_atomic = trunc(max_fee_atomic)
            AND (max_fee_atomic)::text NOT IN ('NaN', 'Infinity', '-Infinity')
        )
    ),
    CONSTRAINT ck_withdrawals_payout_external_id CHECK (kind <> 'payout' OR external_id IS NOT NULL),
    CONSTRAINT ck_withdrawals_prebroadcast CHECK (
        status NOT IN ('queued', 'signing')
        OR (chain_transaction_id IS NULL AND tx_hash IS NULL AND broadcast_at IS NULL)
    ),
    CONSTRAINT ck_withdrawals_public_failure CHECK (
        (
            status = 'failed'
            AND failure_code IS NOT NULL
            AND btrim(failure_code) <> ''
            AND failure_message IS NOT NULL
            AND btrim(failure_message) <> ''
        )
        OR (status <> 'failed' AND failure_code IS NULL AND failure_message IS NULL)
    ),
    CONSTRAINT ck_withdrawals_queue CHECK (
        (status = 'queued' AND next_attempt_at IS NOT NULL)
        OR (status <> 'queued' AND next_attempt_at IS NULL)
    ),
    CONSTRAINT ck_withdrawals_requested_by_not_blank CHECK (btrim(requested_by) <> ''),
    CONSTRAINT ck_withdrawals_source_address CHECK (source_address IS NULL OR btrim(source_address) <> ''),
    CONSTRAINT ck_withdrawals_status CHECK (
        status IN (
            'needs_approval', 'queued', 'signing', 'broadcast', 'confirming', 'confirmed', 'failed'
        )
    ),
    CONSTRAINT ck_withdrawals_terminal CHECK (
        (status IN ('confirmed', 'failed') AND completed_at IS NOT NULL)
        OR (status NOT IN ('confirmed', 'failed') AND completed_at IS NULL)
    ),
    CONSTRAINT ck_withdrawals_updated_not_before_created CHECK (updated_at >= created_at),
    CONSTRAINT ck_withdrawals_usd_value CHECK (
        usd_value IS NULL
        OR (
            kind = 'payout'
            AND usd_value >= (0)::numeric
            AND (usd_value)::text NOT IN ('NaN', 'Infinity')
        )
    ),
    CONSTRAINT fk_withdrawals_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_withdrawals_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT,
    CONSTRAINT fk_withdrawals_chain_transaction FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES public.chain_transactions (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_withdrawals_source_wallet FOREIGN KEY (source_wallet_id, blockchain_id)
        REFERENCES public.deposit_wallets (id, blockchain_id) ON DELETE RESTRICT
);
COMMENT ON COLUMN public.withdrawals.amount IS
    'Positive exact requested amount stored as unbounded PostgreSQL NUMERIC.';
COMMENT ON COLUMN public.withdrawals.destination_type IS
    'The kind of OWNER address supplied: address for Bitcoin/EVM/Tron/XRPL and native SOL, '
    'wallet_owner for a Solana token withdrawal. Never a derived token account -- the outbound '
    'lane derives that itself from (owner, mint), so an already-derived account supplied here '
    'would seed a different one.';

CREATE INDEX idx_withdrawals_after_withdrawal ON public.withdrawals (after_withdrawal_id)
    WHERE after_withdrawal_id IS NOT NULL;
CREATE INDEX idx_withdrawals_approved ON public.withdrawals (approved_at)
    WHERE approved_at IS NOT NULL;
CREATE INDEX idx_withdrawals_chain_transaction ON public.withdrawals (chain_transaction_id)
    WHERE chain_transaction_id IS NOT NULL;
CREATE INDEX idx_withdrawals_completed ON public.withdrawals (blockchain_id, kind, completed_at)
    WHERE completed_at IS NOT NULL;
CREATE INDEX idx_withdrawals_expired_lease ON public.withdrawals (lease_expires_at, id)
    WHERE status = 'signing';
CREATE INDEX idx_withdrawals_internal_moves ON public.withdrawals (blockchain_id, created_at DESC, id DESC)
    WHERE kind <> 'payout';
CREATE INDEX idx_withdrawals_last_sweep ON public.withdrawals (blockchain_id, completed_at DESC)
    WHERE kind = 'sweep' AND status = 'confirmed';
CREATE INDEX idx_withdrawals_listing ON public.withdrawals (created_at DESC, id DESC)
    WHERE kind = 'payout';
CREATE INDEX idx_withdrawals_needs_approval ON public.withdrawals (created_at)
    WHERE kind = 'payout' AND status = 'needs_approval';
CREATE INDEX idx_withdrawals_open ON public.withdrawals (blockchain_id, created_at)
    WHERE status IN ('queued', 'signing', 'broadcast', 'confirming');
CREATE INDEX idx_withdrawals_payout_reference ON public.withdrawals (external_id, id)
    WHERE kind = 'payout';
CREATE INDEX idx_withdrawals_payouts_without_approval ON public.withdrawals (created_at)
    WHERE kind = 'payout' AND approval_reason IS NULL;
CREATE INDEX idx_withdrawals_ready ON public.withdrawals (next_attempt_at, created_at, id)
    WHERE status = 'queued';
CREATE INDEX idx_withdrawals_sweep_source_wallet ON public.withdrawals (source_wallet_id, chain_asset_id, created_at)
    WHERE kind = 'sweep';
CREATE UNIQUE INDEX uq_withdrawals_live_gas_top_up ON public.withdrawals (blockchain_id, destination_address)
    WHERE kind = 'gas_top_up' AND status IN ('queued', 'signing', 'broadcast', 'confirming');
CREATE UNIQUE INDEX uq_withdrawals_live_sweep_source ON public.withdrawals (blockchain_id, source_address)
    WHERE kind = 'sweep' AND status IN ('queued', 'signing', 'broadcast', 'confirming');
CREATE UNIQUE INDEX uq_withdrawals_outbound_identity ON public.withdrawals (id, blockchain_id, chain_asset_id);
CREATE UNIQUE INDEX uq_withdrawals_outbound_scope ON public.withdrawals (id, blockchain_id);

ALTER TABLE public.withdrawals ADD CONSTRAINT fk_withdrawals_after_withdrawal FOREIGN KEY (after_withdrawal_id, blockchain_id)
    REFERENCES public.withdrawals (id, blockchain_id) ON DELETE RESTRICT;

GRANT SELECT, INSERT, UPDATE, DELETE ON public.withdrawals TO fiatless_runtime;
GRANT SELECT ON public.withdrawals TO fiatless_admin;

CREATE TABLE public.bitcoin_utxo_reservations (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    withdrawal_id uuid,
    purpose text NOT NULL,
    status text NOT NULL DEFAULT 'active',
    lease_owner text,
    lease_acquired_at timestamptz,
    lease_expires_at timestamptz,
    lease_fencing_token bigint NOT NULL DEFAULT 0,
    reserved_amount_sat bigint NOT NULL DEFAULT 0,
    input_count integer NOT NULL DEFAULT 0,
    release_reason_code text,
    released_by text,
    terminal_at timestamptz,
    created_by text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT bitcoin_utxo_reservations_pkey PRIMARY KEY (id),
    CONSTRAINT ck_bitcoin_utxo_reservations_amount CHECK (reserved_amount_sat BETWEEN 0 AND 2100000000000000),
    CONSTRAINT ck_bitcoin_utxo_reservations_fencing CHECK (lease_fencing_token >= 0),
    CONSTRAINT ck_bitcoin_utxo_reservations_inputs CHECK (
        input_count >= 0
        AND (status <> 'active' OR input_count > 0)
        AND (input_count = 0) = (reserved_amount_sat = 0)
    ),
    CONSTRAINT ck_bitcoin_utxo_reservations_lease CHECK (
        (
            status = 'active'
            AND lease_owner IS NOT NULL
            AND btrim(lease_owner) <> ''
            AND lease_acquired_at IS NOT NULL
            AND lease_expires_at IS NOT NULL
            AND lease_expires_at > lease_acquired_at
        )
        OR (
            status <> 'active'
            AND lease_owner IS NULL
            AND lease_acquired_at IS NULL
            AND lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_bitcoin_utxo_reservations_purpose CHECK (purpose IN ('withdrawal', 'consolidation')),
    CONSTRAINT ck_bitcoin_utxo_reservations_purpose_link CHECK (
        (purpose = 'withdrawal' AND withdrawal_id IS NOT NULL)
        OR (purpose = 'consolidation' AND withdrawal_id IS NULL)
    ),
    CONSTRAINT ck_bitcoin_utxo_reservations_status CHECK (status IN ('active', 'consumed', 'released')),
    CONSTRAINT ck_bitcoin_utxo_reservations_terminal CHECK (
        (
            status = 'active'
            AND terminal_at IS NULL
            AND release_reason_code IS NULL
            AND released_by IS NULL
        )
        OR (
            status = 'consumed'
            AND terminal_at IS NOT NULL
            AND release_reason_code IS NULL
            AND released_by IS NULL
        )
        OR (
            status = 'released'
            AND terminal_at IS NOT NULL
            AND release_reason_code IS NOT NULL
            AND released_by IS NOT NULL
        )
    ),
    CONSTRAINT fk_bitcoin_utxo_reservations_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id),
    CONSTRAINT fk_bitcoin_utxo_reservations_withdrawal FOREIGN KEY (withdrawal_id)
        REFERENCES public.withdrawals (id)
);

CREATE INDEX idx_bitcoin_utxo_reservations_claim ON public.bitcoin_utxo_reservations (blockchain_id, status, lease_expires_at);
CREATE UNIQUE INDEX uq_bitcoin_utxo_reservations_active_withdrawal ON public.bitcoin_utxo_reservations (withdrawal_id)
    WHERE status = 'active' AND withdrawal_id IS NOT NULL;

GRANT SELECT, INSERT, UPDATE ON public.bitcoin_utxo_reservations TO fiatless_runtime;

CREATE TABLE public.bitcoin_sweep_runs (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    status text NOT NULL DEFAULT 'queued',
    reservation_id uuid,
    treasury_address text NOT NULL,
    lease_owner text,
    lease_acquired_at timestamptz,
    lease_expires_at timestamptz,
    lease_fencing_token bigint NOT NULL DEFAULT 0,
    attempt_count integer NOT NULL DEFAULT 0,
    max_attempts integer NOT NULL DEFAULT 20,
    last_attempt_at timestamptz,
    next_attempt_at timestamptz,
    failure_code text,
    created_by text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT bitcoin_sweep_runs_pkey PRIMARY KEY (id),
    CONSTRAINT ck_bitcoin_sweep_runs_attempt_count_not_negative CHECK (attempt_count >= 0),
    CONSTRAINT ck_bitcoin_sweep_runs_attempts CHECK (attempt_count <= max_attempts),
    CONSTRAINT ck_bitcoin_sweep_runs_created_by_not_blank CHECK (btrim(created_by) <> ''),
    CONSTRAINT ck_bitcoin_sweep_runs_failure CHECK (
        (status = 'failed' AND failure_code IS NOT NULL AND btrim(failure_code) <> '')
        OR (status <> 'failed' AND failure_code IS NULL)
    ),
    CONSTRAINT ck_bitcoin_sweep_runs_lease CHECK (
        (
            status = 'signing'
            AND lease_owner IS NOT NULL
            AND btrim(lease_owner) <> ''
            AND lease_acquired_at IS NOT NULL
            AND lease_expires_at IS NOT NULL
            AND lease_expires_at > lease_acquired_at
            AND lease_fencing_token > 0
            AND attempt_count > 0
            AND last_attempt_at IS NOT NULL
        )
        OR (
            status <> 'signing'
            AND lease_owner IS NULL
            AND lease_acquired_at IS NULL
            AND lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_bitcoin_sweep_runs_lease_fencing_token_not_negative CHECK (lease_fencing_token >= 0),
    CONSTRAINT ck_bitcoin_sweep_runs_max_attempts_positive CHECK (max_attempts > 0),
    CONSTRAINT ck_bitcoin_sweep_runs_reservation_by_status CHECK (
        (status = 'queued' AND reservation_id IS NULL)
        OR status = 'signing'
        OR (status IN ('broadcast', 'confirmed') AND reservation_id IS NOT NULL)
        OR status = 'failed'
    ),
    CONSTRAINT ck_bitcoin_sweep_runs_status CHECK (status IN ('queued', 'signing', 'broadcast', 'confirmed', 'failed')),
    CONSTRAINT ck_bitcoin_sweep_runs_treasury_address_not_blank CHECK (btrim(treasury_address) <> ''),
    CONSTRAINT ck_bitcoin_sweep_runs_updated CHECK (updated_at >= created_at),
    CONSTRAINT fk_bitcoin_sweep_runs_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_bitcoin_sweep_runs_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT,
    CONSTRAINT fk_bitcoin_sweep_runs_reservation FOREIGN KEY (reservation_id)
        REFERENCES public.bitcoin_utxo_reservations (id) ON DELETE RESTRICT
);

CREATE INDEX idx_bitcoin_sweep_runs_claim ON public.bitcoin_sweep_runs (blockchain_id, status, next_attempt_at);
CREATE UNIQUE INDEX uq_bitcoin_sweep_runs_in_flight ON public.bitcoin_sweep_runs (blockchain_id)
    WHERE status IN ('queued', 'signing', 'broadcast');
CREATE UNIQUE INDEX uq_bitcoin_sweep_runs_reservation ON public.bitcoin_sweep_runs (reservation_id)
    WHERE reservation_id IS NOT NULL;

GRANT SELECT, INSERT, UPDATE ON public.bitcoin_sweep_runs TO fiatless_runtime;

CREATE TABLE public.bitcoin_sweep_intents (
    id uuid NOT NULL,
    run_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    reservation_id uuid NOT NULL,
    txid text NOT NULL,
    input_count integer NOT NULL,
    input_total_sat bigint NOT NULL,
    treasury_sat bigint NOT NULL,
    fee_sat bigint NOT NULL,
    treasury_script bytea NOT NULL,
    fee_rate_sat_per_vbyte bigint NOT NULL,
    estimated_vsize integer NOT NULL,
    lock_time bigint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    signed_transaction_bytes bytea,
    signed_transaction_sha256 bytea,
    CONSTRAINT bitcoin_sweep_intents_pkey PRIMARY KEY (id),
    CONSTRAINT uq_bitcoin_sweep_intents_run_txid UNIQUE (run_id, txid),
    CONSTRAINT ck_bitcoin_sweep_intents_amounts CHECK (
        treasury_sat > 0
        AND fee_sat > 0
        AND input_total_sat > 0
        AND input_total_sat <= 2100000000000000
    ),
    CONSTRAINT ck_bitcoin_sweep_intents_balance CHECK (input_total_sat = (treasury_sat + fee_sat)),
    CONSTRAINT ck_bitcoin_sweep_intents_estimated_vsize_range CHECK (estimated_vsize > 0 AND estimated_vsize <= 100000),
    CONSTRAINT ck_bitcoin_sweep_intents_fee_below_principal CHECK (fee_sat < treasury_sat),
    CONSTRAINT ck_bitcoin_sweep_intents_fee_rate_range CHECK (fee_rate_sat_per_vbyte > 0 AND fee_rate_sat_per_vbyte <= 100000),
    CONSTRAINT ck_bitcoin_sweep_intents_input_count_positive CHECK (input_count > 0),
    CONSTRAINT ck_bitcoin_sweep_intents_lock_time_range CHECK (lock_time BETWEEN 0 AND 4294967295),
    CONSTRAINT ck_bitcoin_sweep_intents_relay_floor CHECK (fee_sat >= estimated_vsize),
    CONSTRAINT ck_bitcoin_sweep_intents_treasury_script_not_empty CHECK (octet_length(treasury_script) > 0),
    CONSTRAINT ck_bitcoin_sweep_intents_txid_format CHECK (txid ~ '^[0-9a-f]{64}$'),
    CONSTRAINT fk_bitcoin_sweep_intents_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT,
    CONSTRAINT fk_bitcoin_sweep_intents_reservation FOREIGN KEY (reservation_id)
        REFERENCES public.bitcoin_utxo_reservations (id) ON DELETE RESTRICT,
    CONSTRAINT fk_bitcoin_sweep_intents_run FOREIGN KEY (run_id)
        REFERENCES public.bitcoin_sweep_runs (id) ON DELETE RESTRICT
);
COMMENT ON COLUMN public.bitcoin_sweep_intents.signed_transaction_bytes IS
    'Immutable signed consolidation wire bytes persisted before broadcast; never log or return '
    'this column.';

CREATE INDEX idx_bitcoin_sweep_intents_network_txid ON public.bitcoin_sweep_intents (blockchain_id, txid);
CREATE INDEX idx_bitcoin_sweep_intents_reservation ON public.bitcoin_sweep_intents (reservation_id);
CREATE INDEX idx_bitcoin_sweep_intents_run ON public.bitcoin_sweep_intents (run_id, created_at DESC);

ALTER TABLE public.bitcoin_sweep_intents ADD CONSTRAINT ck_bitcoin_sweep_intents_exact_bytes CHECK (
    signed_transaction_bytes IS NOT NULL
    AND (
        octet_length(signed_transaction_bytes) >= 1
        AND octet_length(signed_transaction_bytes) <= 1048576
    )
    AND signed_transaction_sha256 IS NOT NULL
    AND octet_length(signed_transaction_sha256) = 32
    AND signed_transaction_sha256 = sha256(signed_transaction_bytes)
) NOT VALID;

GRANT SELECT, INSERT ON public.bitcoin_sweep_intents TO fiatless_runtime;

CREATE TABLE public.bitcoin_sweep_broadcast_attempts (
    id uuid NOT NULL,
    run_id uuid NOT NULL,
    sweep_intent_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    attempt_token uuid NOT NULL,
    run_fencing_token bigint NOT NULL,
    provider text NOT NULL,
    worker_id text NOT NULL,
    status text NOT NULL DEFAULT 'started',
    provider_reference text,
    safe_error_code text,
    started_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    completed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT bitcoin_sweep_broadcast_attempts_pkey PRIMARY KEY (id),
    CONSTRAINT bitcoin_sweep_broadcast_attempts_attempt_token_key UNIQUE (attempt_token),
    CONSTRAINT ck_bitcoin_sweep_broadcast_attempts_completed CHECK (completed_at IS NULL OR completed_at >= started_at),
    CONSTRAINT ck_bitcoin_sweep_broadcast_attempts_provider_not_blank CHECK (btrim(provider) <> ''),
    CONSTRAINT ck_bitcoin_sweep_broadcast_attempts_result CHECK (
        (
            status = 'started'
            AND completed_at IS NULL
            AND provider_reference IS NULL
            AND safe_error_code IS NULL
        )
        OR (
            status = 'accepted'
            AND completed_at IS NOT NULL
            AND provider_reference IS NOT NULL
            AND btrim(provider_reference) <> ''
            AND safe_error_code IS NULL
        )
        OR (
            status IN ('rejected', 'ambiguous')
            AND completed_at IS NOT NULL
            AND safe_error_code IS NOT NULL
            AND btrim(safe_error_code) <> ''
        )
    ),
    CONSTRAINT ck_bitcoin_sweep_broadcast_attempts_run_token_positive CHECK (run_fencing_token > 0),
    CONSTRAINT ck_bitcoin_sweep_broadcast_attempts_status CHECK (status IN ('started', 'accepted', 'rejected', 'ambiguous')),
    CONSTRAINT ck_bitcoin_sweep_broadcast_attempts_updated CHECK (updated_at >= created_at),
    CONSTRAINT ck_bitcoin_sweep_broadcast_attempts_worker_id_not_blank CHECK (btrim(worker_id) <> ''),
    CONSTRAINT fk_bitcoin_sweep_broadcast_attempts_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT,
    CONSTRAINT fk_bitcoin_sweep_broadcast_attempts_run FOREIGN KEY (run_id)
        REFERENCES public.bitcoin_sweep_runs (id) ON DELETE RESTRICT,
    CONSTRAINT fk_bitcoin_sweep_broadcast_attempts_sweep_intent FOREIGN KEY (sweep_intent_id)
        REFERENCES public.bitcoin_sweep_intents (id) ON DELETE RESTRICT
);
COMMENT ON TABLE public.bitcoin_sweep_broadcast_attempts IS
    'Every fenced consolidation send, opened before the bytes reach a node so a crash is '
    'recoverable by exact evidence; a resend of the same bytes is its own row.';

CREATE INDEX idx_bitcoin_sweep_broadcast_attempts_intent ON public.bitcoin_sweep_broadcast_attempts (sweep_intent_id, started_at);
CREATE INDEX idx_bitcoin_sweep_broadcast_attempts_started ON public.bitcoin_sweep_broadcast_attempts (started_at, id)
    WHERE status = 'started';
CREATE UNIQUE INDEX uq_bitcoin_sweep_broadcast_attempts_open ON public.bitcoin_sweep_broadcast_attempts (sweep_intent_id)
    WHERE status = 'started';

GRANT SELECT, INSERT, UPDATE ON public.bitcoin_sweep_broadcast_attempts TO fiatless_runtime;

CREATE TABLE public.bitcoin_sweep_transaction_links (
    id uuid NOT NULL,
    run_id uuid NOT NULL,
    sweep_intent_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    tx_hash text NOT NULL,
    address text NOT NULL,
    is_treasury boolean NOT NULL,
    linked_by text NOT NULL,
    linked_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT bitcoin_sweep_transaction_links_pkey PRIMARY KEY (id),
    CONSTRAINT uq_bitcoin_sweep_transaction_links_address UNIQUE (chain_transaction_id, blockchain_id, address),
    CONSTRAINT ck_bitcoin_sweep_transaction_links_address_not_blank CHECK (btrim(address) <> ''),
    CONSTRAINT ck_bitcoin_sweep_transaction_links_linked_by_not_blank CHECK (btrim(linked_by) <> ''),
    CONSTRAINT ck_bitcoin_sweep_transaction_links_tx_hash_format CHECK (tx_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT fk_bitcoin_sweep_transaction_links_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT,
    CONSTRAINT fk_bitcoin_sweep_transaction_links_run FOREIGN KEY (run_id)
        REFERENCES public.bitcoin_sweep_runs (id) ON DELETE RESTRICT,
    CONSTRAINT fk_bitcoin_sweep_transaction_links_sweep_intent FOREIGN KEY (sweep_intent_id)
        REFERENCES public.bitcoin_sweep_intents (id) ON DELETE RESTRICT,
    CONSTRAINT fk_bitcoin_sweep_transaction_links_transaction FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES public.chain_transactions (id, blockchain_id) ON DELETE RESTRICT
);

CREATE INDEX idx_bitcoin_sweep_transaction_links_run ON public.bitcoin_sweep_transaction_links (run_id);
CREATE UNIQUE INDEX uq_bitcoin_sweep_transaction_links_treasury ON public.bitcoin_sweep_transaction_links (chain_transaction_id, blockchain_id)
    WHERE is_treasury;

GRANT SELECT, INSERT ON public.bitcoin_sweep_transaction_links TO fiatless_runtime;

CREATE TABLE public.evm_account_nonce_states (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    address text NOT NULL,
    next_nonce numeric NOT NULL,
    version bigint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT evm_account_nonce_states_pkey PRIMARY KEY (id),
    CONSTRAINT uq_evm_account_nonce_states_account UNIQUE (blockchain_id, address),
    CONSTRAINT uq_evm_account_nonce_states_identity UNIQUE (id, blockchain_id, address),
    CONSTRAINT ck_evm_account_nonce_states_address CHECK (address ~ '^0x[0-9a-f]{40}$' AND address <> '0x0000000000000000000000000000000000000000'),
    CONSTRAINT ck_evm_account_nonce_states_next CHECK (
        next_nonce >= (0)::numeric
        AND trunc(next_nonce) = next_nonce
        AND next_nonce <= '18446744073709551615'::numeric
    ),
    CONSTRAINT ck_evm_account_nonce_states_updated_not_before_created CHECK (updated_at >= created_at),
    CONSTRAINT ck_evm_account_nonce_states_version_not_negative CHECK (version >= 0),
    CONSTRAINT fk_evm_account_nonce_states_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT
);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.evm_account_nonce_states TO fiatless_runtime;

CREATE TABLE public.evm_nonce_allocations (
    id uuid NOT NULL,
    nonce_state_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    address text NOT NULL,
    withdrawal_id uuid NOT NULL,
    generation bigint NOT NULL DEFAULT 1,
    nonce numeric NOT NULL,
    allocation_fencing_token bigint NOT NULL,
    withdrawal_fencing_token bigint NOT NULL,
    allocated_by text NOT NULL,
    status text NOT NULL DEFAULT 'allocated',
    signed_at timestamptz,
    broadcast_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT evm_nonce_allocations_pkey PRIMARY KEY (id),
    CONSTRAINT uq_evm_nonce_allocations_fence UNIQUE (nonce_state_id, allocation_fencing_token),
    CONSTRAINT uq_evm_nonce_allocations_identity UNIQUE (id, withdrawal_id, blockchain_id),
    CONSTRAINT uq_evm_nonce_allocations_nonce UNIQUE (nonce_state_id, nonce),
    CONSTRAINT uq_evm_nonce_allocations_withdrawal_generation UNIQUE (withdrawal_id, generation),
    CONSTRAINT ck_evm_nonce_allocations_allocated_by_not_blank CHECK (btrim(allocated_by) <> ''),
    CONSTRAINT ck_evm_nonce_allocations_allocation_token_positive CHECK (allocation_fencing_token > 0),
    CONSTRAINT ck_evm_nonce_allocations_broadcast_not_before_signed CHECK (broadcast_at IS NULL OR broadcast_at >= signed_at),
    CONSTRAINT ck_evm_nonce_allocations_generation_positive CHECK (generation > 0),
    CONSTRAINT ck_evm_nonce_allocations_lifecycle CHECK (
        (status = 'allocated' AND signed_at IS NULL AND broadcast_at IS NULL)
        OR (status = 'signed' AND signed_at IS NOT NULL AND broadcast_at IS NULL)
        OR (status IN ('broadcast', 'reconciliation_required') AND signed_at IS NOT NULL)
        OR (status = 'confirmed' AND signed_at IS NOT NULL AND broadcast_at IS NOT NULL)
        OR (status = 'replaced' AND signed_at IS NOT NULL)
    ),
    CONSTRAINT ck_evm_nonce_allocations_nonce CHECK (nonce >= (0)::numeric AND trunc(nonce) = nonce AND nonce <= '18446744073709551615'::numeric),
    CONSTRAINT ck_evm_nonce_allocations_signed_not_before_created CHECK (signed_at IS NULL OR signed_at >= created_at),
    CONSTRAINT ck_evm_nonce_allocations_status CHECK (
        status IN (
            'allocated', 'signed', 'broadcast', 'reconciliation_required', 'confirmed', 'replaced'
        )
    ),
    CONSTRAINT ck_evm_nonce_allocations_updated_not_before_created CHECK (updated_at >= created_at),
    CONSTRAINT ck_evm_nonce_allocations_withdrawal_token_positive CHECK (withdrawal_fencing_token > 0),
    CONSTRAINT fk_evm_nonce_allocations_state FOREIGN KEY (nonce_state_id, blockchain_id, address)
        REFERENCES public.evm_account_nonce_states (id, blockchain_id, address) ON DELETE RESTRICT,
    CONSTRAINT fk_evm_nonce_allocations_withdrawal FOREIGN KEY (withdrawal_id, blockchain_id)
        REFERENCES public.withdrawals (id, blockchain_id) ON DELETE RESTRICT
);

CREATE INDEX idx_evm_nonce_allocations_reconciliation ON public.evm_nonce_allocations (updated_at, id)
    WHERE status = 'reconciliation_required';
CREATE UNIQUE INDEX uq_evm_nonce_allocations_one_nonterminal_per_state ON public.evm_nonce_allocations (nonce_state_id)
    WHERE status IN ('allocated', 'signed', 'broadcast', 'reconciliation_required');

GRANT SELECT, INSERT, UPDATE, DELETE ON public.evm_nonce_allocations TO fiatless_runtime;

CREATE TABLE public.signed_transaction_intents (
    id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    signing_generation bigint NOT NULL,
    withdrawal_fencing_token bigint NOT NULL,
    protocol text NOT NULL,
    protocol_identity jsonb NOT NULL,
    evm_nonce_allocation_id uuid,
    tx_hash text NOT NULL,
    signed_transaction_bytes bytea NOT NULL,
    signed_transaction_sha256 bytea NOT NULL,
    signer_key_reference text NOT NULL,
    signed_by text NOT NULL,
    signed_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    tron_expiration timestamptz,
    tron_contract_address text,
    xrpl_account_sequence bigint,
    xrpl_last_ledger_sequence bigint,
    xrpl_source_address text,
    xrpl_destination_address text,
    xrpl_amount_drops bigint,
    xrpl_fee_drops bigint,
    xrpl_issued_currency text,
    xrpl_issued_issuer text,
    xrpl_issued_value numeric,
    solana_last_valid_block_height bigint,
    solana_signed_at_block_height bigint,
    solana_token_mint text,
    solana_rent_lamports bigint,
    solana_fee_payer_address text,
    CONSTRAINT signed_transaction_intents_pkey PRIMARY KEY (id),
    CONSTRAINT uq_signed_transaction_intents_identity UNIQUE (id, withdrawal_id, blockchain_id),
    CONSTRAINT uq_signed_transaction_intents_network_bytes UNIQUE (blockchain_id, signed_transaction_sha256),
    CONSTRAINT uq_signed_transaction_intents_network_hash UNIQUE (blockchain_id, tx_hash),
    CONSTRAINT uq_signed_transaction_intents_withdrawal_generation UNIQUE (withdrawal_id, signing_generation),
    CONSTRAINT ck_signed_transaction_intents_bytes_size CHECK (
        octet_length(signed_transaction_bytes) >= 1
        AND octet_length(signed_transaction_bytes) <= 1048576
    ),
    CONSTRAINT ck_signed_transaction_intents_protocol CHECK (protocol IN ('evm', 'tron', 'solana', 'xrpl', 'bitcoin')),
    CONSTRAINT ck_signed_transaction_intents_protocol_identity_object CHECK (jsonb_typeof(protocol_identity) = 'object'),
    CONSTRAINT ck_signed_transaction_intents_protocol_nonce CHECK (
        (protocol = 'evm' AND evm_nonce_allocation_id IS NOT NULL)
        OR (protocol <> 'evm' AND evm_nonce_allocation_id IS NULL)
    ),
    CONSTRAINT ck_signed_transaction_intents_sha256_32_bytes CHECK (octet_length(signed_transaction_sha256) = 32),
    CONSTRAINT ck_signed_transaction_intents_signed_by_not_blank CHECK (btrim(signed_by) <> ''),
    CONSTRAINT ck_signed_transaction_intents_signed_within_skew CHECK (signed_at >= (created_at - '00:10:00'::interval)),
    CONSTRAINT ck_signed_transaction_intents_signer_key_not_blank CHECK (btrim(signer_key_reference) <> ''),
    CONSTRAINT ck_signed_transaction_intents_signing_generation_positive CHECK (signing_generation > 0),
    CONSTRAINT ck_signed_transaction_intents_solana CHECK (
        CASE
            WHEN protocol = 'solana' THEN ROW(solana_last_valid_block_height, solana_signed_at_block_height, solana_rent_lamports) IS NOT NULL
            ELSE ROW(solana_last_valid_block_height, solana_signed_at_block_height, solana_token_mint, solana_rent_lamports, solana_fee_payer_address) IS NULL
        END
    ),
    CONSTRAINT ck_signed_transaction_intents_solana_rent_range CHECK (solana_rent_lamports BETWEEN 0 AND 100000000),
    CONSTRAINT ck_signed_transaction_intents_solana_signed_height CHECK (solana_signed_at_block_height > 0),
    CONSTRAINT ck_signed_transaction_intents_solana_token_mint_format CHECK (solana_token_mint IS NULL OR solana_token_mint ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$'),
    CONSTRAINT ck_signed_transaction_intents_solana_valid_height CHECK (solana_last_valid_block_height > 0),
    CONSTRAINT ck_signed_transaction_intents_tron CHECK (
        CASE
            WHEN protocol = 'tron' THEN tron_expiration IS NOT NULL
            ELSE ROW(tron_expiration, tron_contract_address) IS NULL
        END
    ),
    CONSTRAINT ck_signed_transaction_intents_tron_contract_format CHECK (tron_contract_address IS NULL OR tron_contract_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'),
    CONSTRAINT ck_signed_transaction_intents_tx_hash_format CHECK (
        CASE protocol
            WHEN 'evm' THEN tx_hash ~ '^0x[0-9a-f]{64}$'
            WHEN 'tron' THEN tx_hash ~ '^[0-9a-f]{64}$'
            WHEN 'bitcoin' THEN tx_hash ~ '^[0-9a-f]{64}$'
            WHEN 'xrpl' THEN tx_hash ~ '^[0-9A-F]{64}$'
            WHEN 'solana' THEN tx_hash ~ '^[1-9A-HJ-NP-Za-km-z]{86,88}$'
            ELSE false
        END
    ),
    CONSTRAINT ck_signed_transaction_intents_withdrawal_token_positive CHECK (withdrawal_fencing_token > 0),
    CONSTRAINT ck_signed_transaction_intents_xrpl CHECK (
        CASE
            WHEN protocol = 'xrpl' THEN ROW(xrpl_account_sequence, xrpl_last_ledger_sequence, xrpl_source_address, xrpl_destination_address, xrpl_fee_drops) IS NOT NULL
            ELSE ROW(xrpl_account_sequence, xrpl_last_ledger_sequence, xrpl_source_address, xrpl_destination_address, xrpl_amount_drops, xrpl_fee_drops, xrpl_issued_currency, xrpl_issued_issuer, xrpl_issued_value) IS NULL
        END
    ),
    CONSTRAINT ck_signed_transaction_intents_xrpl_amount_range CHECK (xrpl_amount_drops > 0 AND xrpl_amount_drops <= 100000000000000000),
    CONSTRAINT ck_signed_transaction_intents_xrpl_destination CHECK (
        xrpl_destination_address IS NULL
        OR (
            xrpl_destination_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'
            AND xrpl_destination_address <> xrpl_source_address
        )
    ),
    CONSTRAINT ck_signed_transaction_intents_xrpl_fee_range CHECK (xrpl_fee_drops > 0 AND xrpl_fee_drops <= 1000000000),
    CONSTRAINT ck_signed_transaction_intents_xrpl_last_ledger_range CHECK (xrpl_last_ledger_sequence > 0 AND xrpl_last_ledger_sequence <= 4294967295),
    CONSTRAINT ck_signed_transaction_intents_xrpl_sequence_range CHECK (xrpl_account_sequence > 0 AND xrpl_account_sequence <= 4294967295),
    CONSTRAINT ck_signed_transaction_intents_xrpl_source_format CHECK (xrpl_source_address IS NULL OR xrpl_source_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'),
    CONSTRAINT ck_solana_transaction_intents_asset_shape CHECK (solana_token_mint IS NOT NULL OR COALESCE(solana_rent_lamports, (0)::bigint) = 0),
    CONSTRAINT ck_solana_transaction_intents_window CHECK (
        solana_last_valid_block_height > solana_signed_at_block_height
        AND solana_last_valid_block_height <= (solana_signed_at_block_height + 150)
    ),
    CONSTRAINT ck_xrpl_transaction_intents_issued_currency CHECK (
        xrpl_issued_currency IS NULL
        OR (
            xrpl_issued_currency <> 'XRP'
            AND (length(xrpl_issued_currency) = 3 OR xrpl_issued_currency ~ '^[0-9A-F]{40}$')
        )
    ),
    CONSTRAINT ck_xrpl_transaction_intents_issued_issuer CHECK (xrpl_issued_issuer IS NULL OR xrpl_issued_issuer ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'),
    CONSTRAINT ck_xrpl_transaction_intents_issued_value CHECK (
        xrpl_issued_value IS NULL
        OR (
            xrpl_issued_value > (0)::numeric
            AND (xrpl_issued_value)::text NOT IN ('NaN', 'Infinity', '-Infinity')
        )
    ),
    CONSTRAINT ck_xrpl_transaction_intents_one_amount CHECK (
        protocol <> 'xrpl'
        OR (
            xrpl_amount_drops IS NOT NULL
            AND ROW(xrpl_issued_currency, xrpl_issued_issuer, xrpl_issued_value) IS NULL
        )
        OR (
            xrpl_amount_drops IS NULL
            AND ROW(xrpl_issued_currency, xrpl_issued_issuer, xrpl_issued_value) IS NOT NULL
        )
    ),
    CONSTRAINT fk_signed_transaction_intents_evm_nonce FOREIGN KEY (evm_nonce_allocation_id, withdrawal_id, blockchain_id)
        REFERENCES public.evm_nonce_allocations (id, withdrawal_id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_signed_transaction_intents_withdrawal FOREIGN KEY (withdrawal_id, blockchain_id, chain_asset_id)
        REFERENCES public.withdrawals (id, blockchain_id, chain_asset_id) ON DELETE RESTRICT
);
COMMENT ON COLUMN public.signed_transaction_intents.signed_transaction_bytes IS
    'Immutable signed wire bytes persisted before broadcast; never log or return this column.';
COMMENT ON COLUMN public.signed_transaction_intents.tron_expiration IS
    'The durable proof that a Tron transaction can no longer be included, which is what replaces '
    'the EVM nonce for resolving an ambiguous send.';
COMMENT ON COLUMN public.signed_transaction_intents.xrpl_issued_value IS
    'The exact decimal value signed into the Payment Amount object. NUMERIC without a typmod: an '
    'issued amount has no fixed scale.';

CREATE INDEX idx_signed_transaction_intents_tx_hash ON public.signed_transaction_intents (tx_hash);
CREATE INDEX idx_xrpl_transaction_intents_sequence ON public.signed_transaction_intents (blockchain_id, xrpl_source_address, xrpl_account_sequence)
    WHERE xrpl_account_sequence IS NOT NULL;

GRANT SELECT, INSERT ON public.signed_transaction_intents TO fiatless_runtime;
GRANT UPDATE (created_at) ON public.signed_transaction_intents TO fiatless_runtime;

CREATE TABLE public.bitcoin_transaction_intents (
    signed_transaction_intent_id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    reservation_id uuid NOT NULL,
    txid text NOT NULL,
    input_count integer NOT NULL,
    input_total_sat bigint NOT NULL,
    recipient_sat bigint NOT NULL,
    change_sat bigint NOT NULL,
    fee_sat bigint NOT NULL,
    recipient_script bytea NOT NULL,
    change_script bytea,
    fee_rate_sat_per_vbyte bigint NOT NULL,
    estimated_vsize integer NOT NULL,
    lock_time bigint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT bitcoin_transaction_intents_pkey PRIMARY KEY (signed_transaction_intent_id),
    CONSTRAINT uq_bitcoin_transaction_intents_identity UNIQUE (signed_transaction_intent_id, withdrawal_id, blockchain_id),
    CONSTRAINT ck_bitcoin_transaction_intents_amounts CHECK (
        recipient_sat > 0
        AND change_sat >= 0
        AND fee_sat > 0
        AND input_total_sat > 0
        AND input_total_sat <= 2100000000000000
    ),
    CONSTRAINT ck_bitcoin_transaction_intents_balance CHECK (input_total_sat = ((recipient_sat + change_sat) + fee_sat)),
    CONSTRAINT ck_bitcoin_transaction_intents_change_pairing CHECK ((change_sat = 0 AND change_script IS NULL) OR (change_sat > 0 AND change_script IS NOT NULL)),
    CONSTRAINT ck_bitcoin_transaction_intents_change_script_not_empty CHECK (change_script IS NULL OR octet_length(change_script) > 0),
    CONSTRAINT ck_bitcoin_transaction_intents_estimated_vsize_range CHECK (estimated_vsize > 0 AND estimated_vsize <= 100000),
    CONSTRAINT ck_bitcoin_transaction_intents_fee_rate_range CHECK (fee_rate_sat_per_vbyte > 0 AND fee_rate_sat_per_vbyte <= 100000),
    CONSTRAINT ck_bitcoin_transaction_intents_input_count_positive CHECK (input_count > 0),
    CONSTRAINT ck_bitcoin_transaction_intents_lock_time_range CHECK (lock_time BETWEEN 0 AND 4294967295),
    CONSTRAINT ck_bitcoin_transaction_intents_recipient_script_not_empty CHECK (octet_length(recipient_script) > 0),
    CONSTRAINT ck_bitcoin_transaction_intents_relay_floor CHECK (fee_sat >= estimated_vsize),
    CONSTRAINT ck_bitcoin_transaction_intents_txid_format CHECK (txid ~ '^[0-9a-f]{64}$'),
    CONSTRAINT fk_bitcoin_transaction_intents_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT,
    CONSTRAINT fk_bitcoin_transaction_intents_intent FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id)
        REFERENCES public.signed_transaction_intents (id, withdrawal_id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_bitcoin_transaction_intents_reservation FOREIGN KEY (reservation_id)
        REFERENCES public.bitcoin_utxo_reservations (id) ON DELETE RESTRICT
);

CREATE INDEX idx_bitcoin_transaction_intents_reservation ON public.bitcoin_transaction_intents (reservation_id);
CREATE INDEX idx_bitcoin_transaction_intents_withdrawal ON public.bitcoin_transaction_intents (withdrawal_id, created_at DESC);

GRANT SELECT, INSERT ON public.bitcoin_transaction_intents TO fiatless_runtime;

CREATE TABLE public.bitcoin_utxo_ingestion_cursors (
    blockchain_id uuid NOT NULL,
    next_position bigint NOT NULL DEFAULT 0,
    last_run_at timestamptz,
    coins_created bigint NOT NULL DEFAULT 0,
    coins_spent bigint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    replay_position bigint NOT NULL DEFAULT 0,
    CONSTRAINT bitcoin_utxo_ingestion_cursors_pkey PRIMARY KEY (blockchain_id),
    CONSTRAINT ck_bitcoin_utxo_cursors_replay CHECK (replay_position BETWEEN 0 AND next_position),
    CONSTRAINT ck_bitcoin_utxo_ingestion_cursors_coins_created_not_negative CHECK (coins_created >= 0),
    CONSTRAINT ck_bitcoin_utxo_ingestion_cursors_coins_spent_not_negative CHECK (coins_spent >= 0),
    CONSTRAINT ck_bitcoin_utxo_ingestion_cursors_next_position_not_negative CHECK (next_position >= 0),
    CONSTRAINT fk_bitcoin_utxo_ingestion_cursors_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT
);
COMMENT ON COLUMN public.bitcoin_utxo_ingestion_cursors.replay_position IS
    'Trailing cursor: positions in [replay_position, next_position) hold imported history whose '
    'outpoints are not materialised yet. Pulled back by the Bitcoin history page writer, walked '
    'ascending to next_position by the UTXO ingester before it advances the high-water mark.';

GRANT SELECT, INSERT, UPDATE ON public.bitcoin_utxo_ingestion_cursors TO fiatless_runtime;

CREATE TABLE public.bitcoin_utxos (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    txid text NOT NULL,
    vout integer NOT NULL,
    address text NOT NULL,
    script_pubkey bytea NOT NULL,
    amount_sat bigint NOT NULL,
    observed_block_id uuid NOT NULL,
    observed_position bigint NOT NULL,
    chain_transaction_id uuid NOT NULL,
    status text NOT NULL DEFAULT 'available',
    reserved_by_reservation_id uuid,
    spent_by_txid text,
    spent_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    spent_by_reservation_id uuid,
    coinbase boolean NOT NULL DEFAULT false,
    node_missing_since_position bigint,
    CONSTRAINT bitcoin_utxos_pkey PRIMARY KEY (id),
    CONSTRAINT ck_bitcoin_utxos_address CHECK (btrim(address) <> ''),
    CONSTRAINT ck_bitcoin_utxos_amount CHECK (amount_sat > 0 AND amount_sat <= 2100000000000000),
    CONSTRAINT ck_bitcoin_utxos_position CHECK (observed_position >= 0),
    CONSTRAINT ck_bitcoin_utxos_reservation_pairing CHECK (
        (status = 'reserved' AND reserved_by_reservation_id IS NOT NULL)
        OR (status <> 'reserved' AND reserved_by_reservation_id IS NULL)
    ),
    CONSTRAINT ck_bitcoin_utxos_script CHECK (octet_length(script_pubkey) > 0),
    CONSTRAINT ck_bitcoin_utxos_spend_attribution CHECK (spent_by_reservation_id IS NULL OR status = 'spent'),
    CONSTRAINT ck_bitcoin_utxos_spent_pairing CHECK (
        (status = 'spent' AND spent_by_txid IS NOT NULL AND spent_at IS NOT NULL)
        OR (status <> 'spent' AND spent_by_txid IS NULL AND spent_at IS NULL)
    ),
    CONSTRAINT ck_bitcoin_utxos_spent_txid CHECK (spent_by_txid IS NULL OR spent_by_txid ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_bitcoin_utxos_status CHECK (status IN ('available', 'reserved', 'spent')),
    CONSTRAINT ck_bitcoin_utxos_txid CHECK (txid ~ '^[0-9a-f]{64}$' AND txid <> repeat('0', 64)),
    CONSTRAINT ck_bitcoin_utxos_vout CHECK (vout >= 0),
    CONSTRAINT fk_bitcoin_utxos_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id),
    CONSTRAINT fk_bitcoin_utxos_chain_transaction FOREIGN KEY (chain_transaction_id)
        REFERENCES public.chain_transactions (id),
    CONSTRAINT fk_bitcoin_utxos_observed_block FOREIGN KEY (observed_block_id)
        REFERENCES public.chain_blocks (id),
    CONSTRAINT fk_bitcoin_utxos_reserved_by_reservation FOREIGN KEY (reserved_by_reservation_id)
        REFERENCES public.bitcoin_utxo_reservations (id),
    CONSTRAINT fk_bitcoin_utxos_spent_by_reservation FOREIGN KEY (spent_by_reservation_id)
        REFERENCES public.bitcoin_utxo_reservations (id) ON DELETE RESTRICT
);
COMMENT ON COLUMN public.bitcoin_utxos.spent_by_reservation_id IS
    'The reservation this coin was spent under, carried over from reserved_by_reservation_id in '
    'the same statement that clears it; NULL for a coin spent outside any reservation.';
COMMENT ON COLUMN public.bitcoin_utxos.coinbase IS
    'A coinbase output: selected for a payout or a consolidation only once it is 100 blocks deep '
    'at the scanner''s tip.';

CREATE INDEX idx_bitcoin_utxos_address ON public.bitcoin_utxos (blockchain_id, address, status, amount_sat DESC, id);
CREATE INDEX idx_bitcoin_utxos_observed_block ON public.bitcoin_utxos (observed_block_id);
CREATE INDEX idx_bitcoin_utxos_reservation ON public.bitcoin_utxos (reserved_by_reservation_id)
    WHERE reserved_by_reservation_id IS NOT NULL;
CREATE INDEX idx_bitcoin_utxos_selectable ON public.bitcoin_utxos (blockchain_id, status, amount_sat DESC, id)
    WHERE status = 'available';
CREATE INDEX idx_bitcoin_utxos_spent_reservation ON public.bitcoin_utxos (spent_by_reservation_id)
    WHERE spent_by_reservation_id IS NOT NULL;
CREATE UNIQUE INDEX uq_bitcoin_utxos_outpoint ON public.bitcoin_utxos (blockchain_id, txid, vout);

GRANT SELECT, INSERT, UPDATE ON public.bitcoin_utxos TO fiatless_runtime;

CREATE TABLE public.chain_address_balances (
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    address text NOT NULL,
    confirmed_amount numeric NOT NULL,
    CONSTRAINT chain_address_balances_pkey PRIMARY KEY (blockchain_id, chain_asset_id, address)
);

GRANT SELECT, INSERT, UPDATE ON public.chain_address_balances TO fiatless_runtime;

CREATE TABLE public.chain_events (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    block_id uuid,
    block_position bigint,
    block_hash text,
    event_key text NOT NULL,
    tx_id text NOT NULL,
    event_kind text NOT NULL,
    source text NOT NULL,
    status text NOT NULL,
    finality text NOT NULL,
    allowlist_revision bigint NOT NULL,
    event_time timestamptz,
    metadata jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    chain_transaction_id uuid,
    CONSTRAINT chain_events_pkey PRIMARY KEY (id),
    CONSTRAINT uq_chain_events_blockchain_key UNIQUE (blockchain_id, event_key),
    CONSTRAINT uq_chain_events_id_blockchain UNIQUE (id, blockchain_id),
    CONSTRAINT ck_chain_events_block_position_not_negative CHECK (block_position >= 0),
    CONSTRAINT ck_chain_events_event_key_not_blank CHECK (btrim(event_key) <> ''),
    CONSTRAINT ck_chain_events_event_kind_not_blank CHECK (btrim(event_kind) <> ''),
    CONSTRAINT ck_chain_events_finality CHECK (finality IN ('provisional', 'confirmed', 'finalized')),
    CONSTRAINT ck_chain_events_metadata_object CHECK (jsonb_typeof(metadata) = 'object'),
    CONSTRAINT ck_chain_events_node_block CHECK (source <> 'node' OR block_id IS NOT NULL),
    CONSTRAINT ck_chain_events_source CHECK (source IN ('node', 'indexer')),
    CONSTRAINT ck_chain_events_status CHECK (status IN ('observed', 'canonical', 'orphaned')),
    CONSTRAINT ck_chain_events_tx_id_not_blank CHECK (btrim(tx_id) <> ''),
    CONSTRAINT fk_chain_events_allowlist FOREIGN KEY (blockchain_id, allowlist_revision)
        REFERENCES public.asset_allowlist_revisions (blockchain_id, revision) ON DELETE RESTRICT,
    CONSTRAINT fk_chain_events_block FOREIGN KEY (block_id, blockchain_id)
        REFERENCES public.chain_blocks (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_chain_events_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT,
    CONSTRAINT fk_chain_events_chain_transaction FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES public.chain_transactions (id, blockchain_id) ON DELETE RESTRICT
);

CREATE INDEX idx_chain_events_block ON public.chain_events (block_id);
CREATE INDEX idx_chain_events_chain_transaction ON public.chain_events (chain_transaction_id)
    WHERE chain_transaction_id IS NOT NULL;
CREATE INDEX idx_chain_events_position ON public.chain_events (blockchain_id, block_position)
    WHERE block_position IS NOT NULL;
CREATE INDEX idx_chain_events_tx_id ON public.chain_events (blockchain_id, tx_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.chain_events TO fiatless_runtime;

CREATE TABLE public.chain_effects (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    event_id uuid NOT NULL,
    effect_key text NOT NULL,
    effect_index integer NOT NULL,
    chain_asset_id uuid NOT NULL,
    wallet_id uuid,
    address text NOT NULL,
    amount numeric NOT NULL,
    raw_amount text NOT NULL,
    kind text NOT NULL,
    metadata jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT chain_effects_pkey PRIMARY KEY (id),
    CONSTRAINT uq_chain_effects_event_index UNIQUE (event_id, effect_index),
    CONSTRAINT uq_chain_effects_event_key UNIQUE (event_id, effect_key),
    CONSTRAINT ck_chain_effects_address_not_blank CHECK (btrim(address) <> ''),
    CONSTRAINT ck_chain_effects_amount_nonzero CHECK (amount <> (0)::numeric AND (amount)::text NOT IN ('NaN', 'Infinity', '-Infinity')),
    CONSTRAINT ck_chain_effects_effect_index_not_negative CHECK (effect_index >= 0),
    CONSTRAINT ck_chain_effects_effect_key_not_blank CHECK (btrim(effect_key) <> ''),
    CONSTRAINT ck_chain_effects_kind CHECK (kind IN ('balance_delta', 'fee', 'utxo_created', 'utxo_spent')),
    CONSTRAINT ck_chain_effects_metadata_object CHECK (jsonb_typeof(metadata) = 'object'),
    CONSTRAINT ck_chain_effects_raw_amount_not_blank CHECK (btrim(raw_amount) <> ''),
    CONSTRAINT fk_chain_effects_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_chain_effects_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT,
    CONSTRAINT fk_chain_effects_event FOREIGN KEY (event_id, blockchain_id)
        REFERENCES public.chain_events (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_chain_effects_wallet FOREIGN KEY (wallet_id)
        REFERENCES public.wallets (id) ON DELETE SET NULL
);
COMMENT ON COLUMN public.chain_effects.amount IS
    'Signed exact state delta stored as unbounded PostgreSQL NUMERIC (no typmod).';
COMMENT ON COLUMN public.chain_effects.raw_amount IS
    'Canonical amount representation received from the node/indexer before normalization.';

CREATE INDEX idx_chain_effects_asset_address ON public.chain_effects (chain_asset_id, address);
CREATE INDEX idx_chain_effects_deposit_credits ON public.chain_effects (created_at)
    WHERE wallet_id IS NOT NULL AND kind = 'balance_delta' AND amount > (0)::numeric;
CREATE INDEX idx_chain_effects_wallet_asset_created ON public.chain_effects (wallet_id, chain_asset_id, created_at)
    WHERE wallet_id IS NOT NULL;
CREATE UNIQUE INDEX uq_chain_effects_outbound_identity ON public.chain_effects (id, blockchain_id, chain_asset_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.chain_effects TO fiatless_runtime;

CREATE TABLE public.chain_event_observations (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_event_id uuid NOT NULL,
    source text NOT NULL,
    provider text NOT NULL,
    observation_key text NOT NULL,
    block_position bigint NOT NULL,
    block_hash text NOT NULL,
    content_hash bytea NOT NULL,
    metadata jsonb NOT NULL DEFAULT '{}'::jsonb,
    first_observed_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_observed_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT chain_event_observations_pkey PRIMARY KEY (id),
    CONSTRAINT uq_chain_event_observations_identity UNIQUE (blockchain_id, chain_event_id, source, provider, observation_key),
    CONSTRAINT ck_chain_event_observations_block_hash_not_blank CHECK (btrim(block_hash) <> ''),
    CONSTRAINT ck_chain_event_observations_block_position_not_negative CHECK (block_position >= 0),
    CONSTRAINT ck_chain_event_observations_content_hash_32_bytes CHECK (octet_length(content_hash) = 32),
    CONSTRAINT ck_chain_event_observations_last_not_before_first CHECK (last_observed_at >= first_observed_at),
    CONSTRAINT ck_chain_event_observations_metadata_object CHECK (jsonb_typeof(metadata) = 'object'),
    CONSTRAINT ck_chain_event_observations_observation_key_not_blank CHECK (btrim(observation_key) <> ''),
    CONSTRAINT ck_chain_event_observations_provider_not_blank CHECK (btrim(provider) <> ''),
    CONSTRAINT ck_chain_event_observations_source CHECK (source IN ('node', 'indexer')),
    CONSTRAINT fk_chain_event_observations_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT,
    CONSTRAINT fk_chain_event_observations_event FOREIGN KEY (chain_event_id, blockchain_id)
        REFERENCES public.chain_events (id, blockchain_id) ON DELETE RESTRICT
);

CREATE INDEX idx_chain_event_observations_event ON public.chain_event_observations (chain_event_id, source, first_observed_at);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.chain_event_observations TO fiatless_runtime;

CREATE TABLE public.chain_ingest_conflicts (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    event_key text NOT NULL,
    incumbent_source text NOT NULL,
    observed_source text NOT NULL,
    incumbent_content_hash bytea NOT NULL,
    observed_content_hash bytea NOT NULL,
    details jsonb NOT NULL DEFAULT '{}'::jsonb,
    detected_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT chain_ingest_conflicts_pkey PRIMARY KEY (id),
    CONSTRAINT ck_chain_ingest_conflicts_contents_differ CHECK (incumbent_content_hash <> observed_content_hash),
    CONSTRAINT ck_chain_ingest_conflicts_details_object CHECK (jsonb_typeof(details) = 'object'),
    CONSTRAINT ck_chain_ingest_conflicts_event_key_not_blank CHECK (btrim(event_key) <> ''),
    CONSTRAINT ck_chain_ingest_conflicts_incumbent_content_hash_32_bytes CHECK (octet_length(incumbent_content_hash) = 32),
    CONSTRAINT ck_chain_ingest_conflicts_incumbent_source CHECK (incumbent_source IN ('node', 'indexer')),
    CONSTRAINT ck_chain_ingest_conflicts_observed_content_hash_32_bytes CHECK (octet_length(observed_content_hash) = 32),
    CONSTRAINT ck_chain_ingest_conflicts_observed_source CHECK (observed_source IN ('node', 'indexer')),
    CONSTRAINT fk_chain_ingest_conflicts_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT
);

CREATE UNIQUE INDEX uq_chain_ingest_conflicts_event ON public.chain_ingest_conflicts (blockchain_id, event_key);

GRANT SELECT, INSERT ON public.chain_ingest_conflicts TO fiatless_runtime;

CREATE TABLE public.chain_runtime_identities (
    blockchain_id uuid NOT NULL,
    namespace text NOT NULL,
    reference text NOT NULL,
    activated_at timestamptz NOT NULL,
    created_by text NOT NULL,
    change_reason text NOT NULL,
    CONSTRAINT chain_runtime_identities_pkey PRIMARY KEY (blockchain_id),
    CONSTRAINT uq_chain_runtime_identities_protocol UNIQUE (namespace, reference),
    CONSTRAINT ck_chain_runtime_identities_audit CHECK (btrim(created_by) <> '' AND btrim(change_reason) <> ''),
    CONSTRAINT ck_chain_runtime_identities_namespace CHECK (namespace ~ '^[-a-z0-9]{3,8}$'),
    CONSTRAINT ck_chain_runtime_identities_reference CHECK (reference ~ '^[-_a-zA-Z0-9]{1,32}$'),
    CONSTRAINT fk_chain_runtime_identities_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT
);
COMMENT ON TABLE public.chain_runtime_identities IS
    'Immutable audited binding from an internal blockchain UUID to one CAIP-2 '
    'namespace/reference protocol identity.';
COMMENT ON COLUMN public.chain_runtime_identities.namespace IS
    'CAIP-2 namespace, for example eip155. Protocol-specific loaders apply stricter reference '
    'rules.';
COMMENT ON COLUMN public.chain_runtime_identities.reference IS
    'CAIP-2 reference. EVM runtime composition requires a canonical positive int64 decimal '
    'eip155 reference.';

GRANT SELECT, INSERT, UPDATE, DELETE ON public.chain_runtime_identities TO fiatless_runtime;

CREATE TABLE public.chain_signer_bindings (
    blockchain_id uuid NOT NULL,
    signer_profile text NOT NULL,
    derivation_scheme text NOT NULL,
    coin_type bigint NOT NULL,
    main_address text NOT NULL,
    main_derivation_path text NOT NULL,
    activated_at timestamptz NOT NULL,
    created_by text NOT NULL,
    change_reason text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT chain_signer_bindings_pkey PRIMARY KEY (blockchain_id),
    CONSTRAINT ck_chain_signer_bindings_coin_type CHECK (coin_type >= 0 AND coin_type < 2147483648),
    CONSTRAINT ck_chain_signer_bindings_profile CHECK (signer_profile ~ '^[a-z][a-z0-9._-]{0,99}$'),
    CONSTRAINT ck_chain_signer_bindings_scheme CHECK (derivation_scheme ~ '^[a-z][a-z0-9._-]{0,31}$'),
    CONSTRAINT ck_chain_signer_bindings_values CHECK (
        btrim(main_address) <> ''
        AND btrim(main_derivation_path) <> ''
        AND btrim(created_by) <> ''
        AND btrim(change_reason) <> ''
        AND activated_at >= created_at
    ),
    CONSTRAINT fk_chain_signer_bindings_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT
);
COMMENT ON TABLE public.chain_signer_bindings IS
    'Immutable audited binding from a blockchain UUID to its custody derivation namespace and '
    'derived index-0 identity.';

GRANT SELECT, INSERT, UPDATE, DELETE ON public.chain_signer_bindings TO fiatless_runtime;

CREATE TABLE public.chain_signer_binding_revisions (
    blockchain_id uuid NOT NULL,
    revision integer NOT NULL,
    previous_signer_profile text NOT NULL,
    previous_derivation_scheme text NOT NULL,
    previous_coin_type bigint NOT NULL,
    previous_main_address text NOT NULL,
    previous_main_derivation_path text NOT NULL,
    signer_profile text NOT NULL,
    derivation_scheme text NOT NULL,
    coin_type bigint NOT NULL,
    main_address text NOT NULL,
    main_derivation_path text NOT NULL,
    left_behind jsonb NOT NULL DEFAULT '[]'::jsonb,
    audit_event_id uuid NOT NULL,
    created_by text NOT NULL,
    change_reason text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT transaction_timestamp(),
    CONSTRAINT chain_signer_binding_revisions_pkey PRIMARY KEY (blockchain_id, revision),
    CONSTRAINT ck_chain_signer_binding_revisions_changes CHECK (
        signer_profile IS DISTINCT FROM previous_signer_profile
        OR derivation_scheme IS DISTINCT FROM previous_derivation_scheme
        OR coin_type IS DISTINCT FROM previous_coin_type
        OR main_address IS DISTINCT FROM previous_main_address
        OR main_derivation_path IS DISTINCT FROM previous_main_derivation_path
    ),
    CONSTRAINT ck_chain_signer_binding_revisions_coin_type CHECK (coin_type >= 0 AND coin_type < 2147483648),
    CONSTRAINT ck_chain_signer_binding_revisions_left_behind CHECK (jsonb_typeof(left_behind) = 'array'),
    CONSTRAINT ck_chain_signer_binding_revisions_profile CHECK (signer_profile ~ '^[a-z][a-z0-9._-]{0,99}$'),
    CONSTRAINT ck_chain_signer_binding_revisions_revision CHECK (revision > 0),
    CONSTRAINT ck_chain_signer_binding_revisions_scheme CHECK (derivation_scheme ~ '^[a-z][a-z0-9._-]{0,31}$'),
    CONSTRAINT ck_chain_signer_binding_revisions_values CHECK (
        btrim(main_address) <> ''
        AND btrim(main_derivation_path) <> ''
        AND btrim(created_by) <> ''
        AND btrim(change_reason) <> ''
    ),
    CONSTRAINT fk_chain_signer_binding_revisions_audit_event FOREIGN KEY (audit_event_id)
        REFERENCES public.audit_events (id),
    CONSTRAINT fk_chain_signer_binding_revisions_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.chain_signer_bindings (blockchain_id) ON DELETE RESTRICT
);

GRANT SELECT ON public.chain_signer_binding_revisions TO fiatless_runtime;

CREATE TABLE public.chain_sweep_policies (
    chain_asset_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    minimum_sweep_amount numeric NOT NULL,
    retain_amount numeric NOT NULL DEFAULT 0,
    changed_by text NOT NULL,
    change_reason text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    enabled boolean NOT NULL DEFAULT true,
    CONSTRAINT chain_sweep_policies_pkey PRIMARY KEY (chain_asset_id),
    CONSTRAINT ck_chain_sweep_policies_changed_by CHECK (btrim(changed_by) <> ''),
    CONSTRAINT ck_chain_sweep_policies_minimum CHECK (minimum_sweep_amount > (0)::numeric),
    CONSTRAINT ck_chain_sweep_policies_reason CHECK (btrim(change_reason) <> ''),
    CONSTRAINT ck_chain_sweep_policies_retain CHECK (retain_amount >= (0)::numeric),
    CONSTRAINT ck_chain_sweep_policies_updated_not_before_created CHECK (updated_at >= created_at),
    CONSTRAINT fk_chain_sweep_policies_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id)
);

CREATE INDEX idx_chain_sweep_policies_network ON public.chain_sweep_policies (blockchain_id, chain_asset_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.chain_sweep_policies TO fiatless_runtime;

CREATE TABLE public.chain_sweep_switches (
    blockchain_id uuid NOT NULL,
    enabled boolean NOT NULL,
    changed_by text NOT NULL,
    change_reason text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    interval_minutes integer,
    last_pass_at timestamptz,
    CONSTRAINT chain_sweep_switches_pkey PRIMARY KEY (blockchain_id),
    CONSTRAINT ck_chain_sweep_switches_changed_by CHECK (btrim(changed_by) <> ''),
    CONSTRAINT ck_chain_sweep_switches_interval CHECK (interval_minutes IS NULL OR interval_minutes BETWEEN 1 AND 10080),
    CONSTRAINT ck_chain_sweep_switches_reason CHECK (btrim(change_reason) <> ''),
    CONSTRAINT ck_chain_sweep_switches_times CHECK (updated_at >= created_at),
    CONSTRAINT fk_chain_sweep_switches_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id)
);

GRANT SELECT, INSERT, UPDATE ON public.chain_sweep_switches TO fiatless_runtime;
GRANT SELECT ON public.chain_sweep_switches TO fiatless_admin;

CREATE TABLE public.chain_sync_checkpoints (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    stream text NOT NULL,
    next_position bigint NOT NULL,
    last_block_id uuid,
    last_block_hash text,
    allowlist_revision bigint NOT NULL,
    version bigint NOT NULL DEFAULT 0,
    lease_owner text,
    lease_expires_at timestamptz,
    last_error text,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    lease_acquired_at timestamptz,
    observed_position bigint,
    observed_hash text,
    safe_position bigint,
    safe_hash text,
    finalized_position bigint,
    finalized_hash text,
    node_heads_observed_at timestamptz,
    last_successful_scan_at timestamptz,
    scanner_stale boolean NOT NULL DEFAULT true,
    scanner_lag bigint,
    halted_at timestamptz,
    halt_reason text,
    CONSTRAINT chain_sync_checkpoints_pkey PRIMARY KEY (id),
    CONSTRAINT uq_chain_sync_checkpoints_stream UNIQUE (blockchain_id, stream),
    CONSTRAINT ck_chain_sync_checkpoints_finalized_position_not_negative CHECK (finalized_position >= 0),
    CONSTRAINT ck_chain_sync_checkpoints_heads CHECK (
        (
            observed_position IS NULL
            AND observed_hash IS NULL
            AND safe_position IS NULL
            AND safe_hash IS NULL
            AND finalized_position IS NULL
            AND finalized_hash IS NULL
            AND node_heads_observed_at IS NULL
        )
        OR (
            observed_position IS NOT NULL
            AND observed_hash IS NOT NULL
            AND btrim(observed_hash) <> ''
            AND node_heads_observed_at IS NOT NULL
            AND (
                safe_position IS NULL
                OR (
                    safe_hash IS NOT NULL
                    AND btrim(safe_hash) <> ''
                    AND safe_position <= observed_position
                )
            )
            AND (
                finalized_position IS NULL
                OR (
                    finalized_hash IS NOT NULL
                    AND btrim(finalized_hash) <> ''
                    AND finalized_position <= COALESCE(safe_position, observed_position)
                )
            )
            AND (safe_position IS NOT NULL OR safe_hash IS NULL)
            AND (finalized_position IS NOT NULL OR finalized_hash IS NULL)
        )
    ),
    CONSTRAINT ck_chain_sync_checkpoints_lease CHECK (
        (lease_owner IS NULL AND lease_acquired_at IS NULL AND lease_expires_at IS NULL)
        OR (
            lease_owner IS NOT NULL
            AND btrim(lease_owner) <> ''
            AND lease_acquired_at IS NOT NULL
            AND lease_expires_at IS NOT NULL
            AND lease_expires_at > lease_acquired_at
        )
    ),
    CONSTRAINT ck_chain_sync_checkpoints_next_position_not_negative CHECK (next_position >= 0),
    CONSTRAINT ck_chain_sync_checkpoints_observed_position_not_negative CHECK (observed_position >= 0),
    CONSTRAINT ck_chain_sync_checkpoints_safe_position_not_negative CHECK (safe_position >= 0),
    CONSTRAINT ck_chain_sync_checkpoints_scan_health CHECK (
        (last_successful_scan_at IS NULL OR node_heads_observed_at IS NOT NULL)
        AND (
            (halted_at IS NULL AND halt_reason IS NULL)
            OR (halted_at IS NOT NULL AND halt_reason IS NOT NULL AND btrim(halt_reason) <> '')
        )
    ),
    CONSTRAINT ck_chain_sync_checkpoints_scanner_lag_not_negative CHECK (scanner_lag >= 0),
    CONSTRAINT ck_chain_sync_checkpoints_stream_not_blank CHECK (btrim(stream) <> ''),
    CONSTRAINT ck_chain_sync_checkpoints_version_not_negative CHECK (version >= 0),
    CONSTRAINT fk_chain_sync_checkpoints_allowlist FOREIGN KEY (blockchain_id, allowlist_revision)
        REFERENCES public.asset_allowlist_revisions (blockchain_id, revision) ON DELETE RESTRICT,
    CONSTRAINT fk_chain_sync_checkpoints_block FOREIGN KEY (last_block_id, blockchain_id)
        REFERENCES public.chain_blocks (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_chain_sync_checkpoints_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT
);
COMMENT ON COLUMN public.chain_sync_checkpoints.next_position IS
    'Next contiguous position. A wallet history boundary is frozen as next_position - 1 while '
    'this row is locked.';
COMMENT ON COLUMN public.chain_sync_checkpoints.scanner_stale IS
    'True until a scanner has persisted a recent, continuously verified canonical head.';

CREATE UNIQUE INDEX uq_chain_sync_checkpoints_id_blockchain ON public.chain_sync_checkpoints (id, blockchain_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.chain_sync_checkpoints TO fiatless_runtime;
GRANT SELECT ON public.chain_sync_checkpoints TO fiatless_admin;

CREATE TABLE public.confirmation_policy_heads (
    blockchain_id uuid NOT NULL,
    policy_id uuid NOT NULL,
    policy_version bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT confirmation_policy_heads_pkey PRIMARY KEY (blockchain_id),
    CONSTRAINT fk_confirmation_policy_heads_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT,
    CONSTRAINT fk_confirmation_policy_heads_policy FOREIGN KEY (policy_id, policy_version, blockchain_id)
        REFERENCES public.confirmation_policies (id, version, blockchain_id) ON DELETE RESTRICT
);

CREATE INDEX idx_confirmation_policy_heads_policy ON public.confirmation_policy_heads (policy_id, policy_version, blockchain_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.confirmation_policy_heads TO fiatless_runtime;
GRANT SELECT ON public.confirmation_policy_heads TO fiatless_admin;

CREATE TABLE public.database_identities (
    singleton boolean NOT NULL DEFAULT true,
    system_identifier text NOT NULL,
    timeline bigint NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT database_identities_pkey PRIMARY KEY (singleton),
    CONSTRAINT ck_database_identities_identity CHECK (system_identifier ~ '^[0-9]+$' AND timeline > 0),
    CONSTRAINT ck_database_identities_singleton CHECK (singleton)
);

GRANT SELECT, INSERT, UPDATE ON public.database_identities TO fiatless_runtime;

CREATE TABLE public.deposit_balance_read_failures (
    deposit_wallet_id uuid NOT NULL,
    failed_at timestamptz,
    CONSTRAINT deposit_balance_read_failures_pkey PRIMARY KEY (deposit_wallet_id),
    CONSTRAINT fk_deposit_balance_read_failures_wallet FOREIGN KEY (deposit_wallet_id)
        REFERENCES public.deposit_wallets (id)
);

GRANT SELECT, INSERT, UPDATE ON public.deposit_balance_read_failures TO fiatless_runtime;

CREATE TABLE public.deposit_balance_readings (
    deposit_wallet_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    from_position bigint NOT NULL,
    to_position bigint NOT NULL,
    block_hash text,
    balance numeric NOT NULL,
    read_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    earlier_from_position bigint,
    earlier_to_position bigint,
    earlier_block_hash text,
    earlier_balance numeric,
    compared_at timestamptz,
    CONSTRAINT deposit_balance_readings_pkey PRIMARY KEY (deposit_wallet_id, chain_asset_id),
    CONSTRAINT ck_deposit_balance_readings_balance CHECK (balance >= (0)::numeric AND balance <> 'Infinity'::numeric AND (balance)::text <> 'NaN'),
    CONSTRAINT ck_deposit_balance_readings_compared CHECK (compared_at IS NULL OR earlier_balance IS NOT NULL),
    CONSTRAINT ck_deposit_balance_readings_earlier CHECK (
        (earlier_balance IS NULL) = (earlier_from_position IS NULL)
        AND (earlier_balance IS NULL) = (earlier_to_position IS NULL)
        AND (earlier_block_hash IS NULL OR earlier_balance IS NOT NULL)
        AND (
            earlier_balance IS NULL
            OR (
                earlier_balance >= (0)::numeric
                AND earlier_balance <> 'Infinity'::numeric
                AND (earlier_balance)::text <> 'NaN'
                AND earlier_from_position >= 0
                AND earlier_to_position >= earlier_from_position
            )
        )
    ),
    CONSTRAINT ck_deposit_balance_readings_hashes CHECK (
        (block_hash IS NULL OR btrim(block_hash) <> '')
        AND (earlier_block_hash IS NULL OR btrim(earlier_block_hash) <> '')
    ),
    CONSTRAINT ck_deposit_balance_readings_window CHECK (from_position >= 0 AND to_position >= from_position),
    CONSTRAINT fk_deposit_balance_readings_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT fk_deposit_balance_readings_wallet FOREIGN KEY (deposit_wallet_id, blockchain_id)
        REFERENCES public.deposit_wallets (id, blockchain_id)
);

CREATE INDEX idx_deposit_balance_readings_pairs ON public.deposit_balance_readings (blockchain_id)
    WHERE compared_at IS NULL AND earlier_balance IS NOT NULL;

GRANT SELECT, INSERT, UPDATE ON public.deposit_balance_readings TO fiatless_runtime;

CREATE TABLE public.ledger_accounts (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    status text NOT NULL DEFAULT 'active',
    lock_version bigint NOT NULL DEFAULT 0,
    status_reason_code text,
    metadata jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT ledger_accounts_pkey PRIMARY KEY (id),
    CONSTRAINT uq_ledger_accounts_asset UNIQUE (chain_asset_id),
    CONSTRAINT uq_ledger_accounts_identity UNIQUE (id, blockchain_id, chain_asset_id),
    CONSTRAINT ck_ledger_accounts_lock_version_not_negative CHECK (lock_version >= 0),
    CONSTRAINT ck_ledger_accounts_metadata_object CHECK (jsonb_typeof(metadata) = 'object'),
    CONSTRAINT ck_ledger_accounts_reason CHECK (
        (status = 'active' AND status_reason_code IS NULL)
        OR (
            status <> 'active'
            AND status_reason_code IS NOT NULL
            AND btrim(status_reason_code) <> ''
        )
    ),
    CONSTRAINT ck_ledger_accounts_status CHECK (status IN ('active', 'frozen')),
    CONSTRAINT ck_ledger_accounts_updated_not_before_created CHECK (updated_at >= created_at),
    CONSTRAINT fk_ledger_accounts_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_ledger_accounts_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT
);

CREATE INDEX idx_ledger_accounts_status ON public.ledger_accounts (status, blockchain_id, chain_asset_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.ledger_accounts TO fiatless_runtime;

CREATE TABLE public.ledger_postings (
    id uuid NOT NULL,
    ledger_account_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    direction text NOT NULL,
    amount numeric NOT NULL,
    role text NOT NULL,
    source_type text NOT NULL,
    chain_effect_id uuid,
    withdrawal_id uuid,
    audit_event_id uuid,
    reverses_posting_id uuid,
    description text,
    created_by text NOT NULL,
    effective_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT ledger_postings_pkey PRIMARY KEY (id),
    CONSTRAINT uq_ledger_postings_identity UNIQUE (id, ledger_account_id, withdrawal_id),
    CONSTRAINT ck_ledger_postings_amount_positive CHECK (amount > (0)::numeric AND (amount)::text NOT IN ('NaN', 'Infinity', '-Infinity')),
    CONSTRAINT ck_ledger_postings_created_by_not_blank CHECK (btrim(created_by) <> ''),
    CONSTRAINT ck_ledger_postings_description_not_blank CHECK (description IS NULL OR btrim(description) <> ''),
    CONSTRAINT ck_ledger_postings_direction CHECK (direction IN ('credit', 'debit')),
    CONSTRAINT ck_ledger_postings_role CHECK (
        role IN (
            'chain_effect', 'principal', 'network_fee', 'rent', 'issuer_fee', 'adjustment',
            'reversal'
        )
    ),
    CONSTRAINT ck_ledger_postings_source CHECK (
        (
            source_type = 'chain_effect'
            AND chain_effect_id IS NOT NULL
            AND withdrawal_id IS NULL
            AND audit_event_id IS NULL
            AND reverses_posting_id IS NULL
            AND role IN ('chain_effect', 'network_fee', 'rent', 'issuer_fee')
        )
        OR (
            source_type = 'withdrawal_settlement'
            AND chain_effect_id IS NULL
            AND withdrawal_id IS NOT NULL
            AND audit_event_id IS NULL
            AND reverses_posting_id IS NULL
            AND role IN ('principal', 'network_fee', 'rent')
        )
        OR (
            source_type = 'operator_adjustment'
            AND chain_effect_id IS NULL
            AND withdrawal_id IS NULL
            AND audit_event_id IS NOT NULL
            AND reverses_posting_id IS NULL
            AND role = 'adjustment'
        )
        OR (
            source_type = 'reversal'
            AND chain_effect_id IS NULL
            AND withdrawal_id IS NULL
            AND audit_event_id IS NOT NULL
            AND reverses_posting_id IS NOT NULL
            AND role = 'reversal'
        )
    ),
    CONSTRAINT ck_ledger_postings_source_type CHECK (source_type IN ('chain_effect', 'withdrawal_settlement', 'operator_adjustment', 'reversal')),
    CONSTRAINT fk_ledger_postings_account FOREIGN KEY (ledger_account_id, blockchain_id, chain_asset_id)
        REFERENCES public.ledger_accounts (id, blockchain_id, chain_asset_id) ON DELETE RESTRICT,
    CONSTRAINT fk_ledger_postings_audit_event FOREIGN KEY (audit_event_id)
        REFERENCES public.audit_events (id) ON DELETE RESTRICT,
    CONSTRAINT fk_ledger_postings_effect FOREIGN KEY (chain_effect_id, blockchain_id, chain_asset_id)
        REFERENCES public.chain_effects (id, blockchain_id, chain_asset_id) ON DELETE RESTRICT,
    CONSTRAINT fk_ledger_postings_withdrawal FOREIGN KEY (withdrawal_id, blockchain_id)
        REFERENCES public.withdrawals (id, blockchain_id) ON DELETE RESTRICT
);
COMMENT ON COLUMN public.ledger_postings.amount IS
    'Positive exact posting magnitude stored as unbounded PostgreSQL NUMERIC; direction carries '
    'the sign.';

CREATE INDEX idx_ledger_postings_balance ON public.ledger_postings (ledger_account_id, created_at, id);
CREATE INDEX idx_ledger_postings_treasury_roots ON public.ledger_postings (blockchain_id, chain_asset_id)
    WHERE source_type <> 'chain_effect' AND reverses_posting_id IS NULL;
CREATE UNIQUE INDEX uq_ledger_postings_adjustment ON public.ledger_postings (ledger_account_id, audit_event_id)
    WHERE source_type = 'operator_adjustment';
CREATE UNIQUE INDEX uq_ledger_postings_effect ON public.ledger_postings (chain_effect_id)
    WHERE chain_effect_id IS NOT NULL;
CREATE UNIQUE INDEX uq_ledger_postings_reversal ON public.ledger_postings (reverses_posting_id)
    WHERE reverses_posting_id IS NOT NULL;
CREATE UNIQUE INDEX uq_ledger_postings_withdrawal ON public.ledger_postings (withdrawal_id, role)
    WHERE withdrawal_id IS NOT NULL;

ALTER TABLE public.ledger_postings ADD CONSTRAINT fk_ledger_postings_reverses_posting FOREIGN KEY (reverses_posting_id)
    REFERENCES public.ledger_postings (id) ON DELETE RESTRICT;

GRANT SELECT, INSERT, UPDATE, DELETE ON public.ledger_postings TO fiatless_runtime;

CREATE TABLE public.deposit_gap_incidents (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    blockchain_id uuid NOT NULL,
    deposit_wallet_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    kind text NOT NULL,
    "position" bigint NOT NULL,
    block_hash text,
    chain_balance numeric NOT NULL,
    ledger_balance numeric NOT NULL,
    delta numeric NOT NULL,
    status text NOT NULL DEFAULT 'open',
    detected_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_seen_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    closed_at timestamptz,
    posting_id uuid,
    audit_event_id uuid,
    console_audit_event_id uuid,
    credited_by text,
    credit_reason text,
    credit_tx_hash text,
    reversal_posting_id uuid,
    CONSTRAINT deposit_gap_incidents_pkey PRIMARY KEY (id),
    CONSTRAINT uq_deposit_gap_incidents_console_audit UNIQUE (console_audit_event_id),
    CONSTRAINT uq_deposit_gap_incidents_posting UNIQUE (posting_id),
    CONSTRAINT uq_deposit_gap_incidents_reversal UNIQUE (reversal_posting_id),
    CONSTRAINT ck_deposit_gap_incidents_closed CHECK ((status = 'open') = (closed_at IS NULL) AND (closed_at IS NULL OR closed_at >= detected_at)),
    CONSTRAINT ck_deposit_gap_incidents_credit CHECK (
        (status IN ('credited', 'superseded')) = (posting_id IS NOT NULL)
        AND (posting_id IS NULL) = (audit_event_id IS NULL)
        AND (posting_id IS NULL) = (console_audit_event_id IS NULL)
        AND (posting_id IS NULL) = (credited_by IS NULL)
        AND (posting_id IS NULL) = (credit_reason IS NULL)
        AND (credit_tx_hash IS NULL OR posting_id IS NOT NULL)
        AND (status NOT IN ('credited', 'superseded') OR kind = 'deposit_gap')
        AND (credited_by IS NULL OR btrim(credited_by) <> '')
        AND (credit_reason IS NULL OR btrim(credit_reason) <> '')
        AND (credit_tx_hash IS NULL OR btrim(credit_tx_hash) <> '')
    ),
    CONSTRAINT ck_deposit_gap_incidents_delta CHECK (
        delta = (chain_balance - ledger_balance)
        AND delta <> (0)::numeric
        AND (kind = 'deposit_gap') = (delta > (0)::numeric)
    ),
    CONSTRAINT ck_deposit_gap_incidents_figures CHECK (
        "position" >= 0
        AND chain_balance >= (0)::numeric
        AND chain_balance <> 'Infinity'::numeric
        AND ledger_balance <> 'Infinity'::numeric
        AND ledger_balance <> '-Infinity'::numeric
        AND (block_hash IS NULL OR btrim(block_hash) <> '')
        AND last_seen_at >= detected_at
    ),
    CONSTRAINT ck_deposit_gap_incidents_kind CHECK (kind IN ('deposit_gap', 'ledger_above_chain')),
    CONSTRAINT ck_deposit_gap_incidents_status CHECK (status IN ('open', 'credited', 'resolved', 'superseded')),
    CONSTRAINT ck_deposit_gap_incidents_superseded CHECK ((status = 'superseded') = (reversal_posting_id IS NOT NULL)),
    CONSTRAINT fk_deposit_gap_incidents_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT fk_deposit_gap_incidents_audit FOREIGN KEY (audit_event_id)
        REFERENCES public.audit_events (id),
    CONSTRAINT fk_deposit_gap_incidents_posting FOREIGN KEY (posting_id)
        REFERENCES public.ledger_postings (id),
    CONSTRAINT fk_deposit_gap_incidents_reversal FOREIGN KEY (reversal_posting_id)
        REFERENCES public.ledger_postings (id),
    CONSTRAINT fk_deposit_gap_incidents_wallet FOREIGN KEY (deposit_wallet_id, blockchain_id)
        REFERENCES public.deposit_wallets (id, blockchain_id)
);

CREATE INDEX idx_deposit_gap_incidents_credited ON public.deposit_gap_incidents (deposit_wallet_id, chain_asset_id)
    WHERE status = 'credited';
CREATE UNIQUE INDEX uq_deposit_gap_incidents_open ON public.deposit_gap_incidents (deposit_wallet_id, chain_asset_id)
    WHERE status = 'open';

GRANT SELECT, INSERT, UPDATE ON public.deposit_gap_incidents TO fiatless_runtime;

CREATE TABLE public.deposit_wallet_requested_assets (
    deposit_wallet_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT deposit_wallet_requested_assets_pkey PRIMARY KEY (deposit_wallet_id, chain_asset_id),
    CONSTRAINT uq_deposit_requested_assets_snapshot UNIQUE (deposit_wallet_id, chain_asset_id, blockchain_id),
    CONSTRAINT fk_deposit_requested_assets_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_deposit_requested_assets_wallet FOREIGN KEY (deposit_wallet_id, blockchain_id)
        REFERENCES public.deposit_wallets (id, blockchain_id) ON DELETE RESTRICT
);

CREATE INDEX idx_deposit_requested_assets_asset ON public.deposit_wallet_requested_assets (chain_asset_id, deposit_wallet_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.deposit_wallet_requested_assets TO fiatless_runtime;
GRANT SELECT ON public.deposit_wallet_requested_assets TO fiatless_admin;

CREATE TABLE public.evm_fee_policies (
    blockchain_id uuid NOT NULL,
    revision bigint NOT NULL,
    gas_headroom_bps integer NOT NULL,
    base_fee_headroom_bps integer NOT NULL,
    slow_fee_multiplier_bps integer NOT NULL,
    normal_fee_multiplier_bps integer NOT NULL,
    fast_fee_multiplier_bps integer NOT NULL,
    maximum_gas_limit bigint NOT NULL,
    maximum_fee_per_gas_atomic numeric NOT NULL,
    maximum_total_fee_atomic numeric NOT NULL,
    created_by text NOT NULL,
    change_reason text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    CONSTRAINT evm_fee_policies_pkey PRIMARY KEY (blockchain_id, revision),
    CONSTRAINT ck_evm_fee_policies_ceilings CHECK (
        maximum_gas_limit > 0
        AND maximum_fee_per_gas_atomic > (0)::numeric
        AND maximum_fee_per_gas_atomic = trunc(maximum_fee_per_gas_atomic)
        AND maximum_fee_per_gas_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric
        AND maximum_total_fee_atomic > (0)::numeric
        AND maximum_total_fee_atomic = trunc(maximum_total_fee_atomic)
        AND maximum_total_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric
    ),
    CONSTRAINT ck_evm_fee_policies_change_reason CHECK (btrim(change_reason) <> ''),
    CONSTRAINT ck_evm_fee_policies_created_by CHECK (btrim(created_by) <> ''),
    CONSTRAINT ck_evm_fee_policies_multipliers CHECK (
        gas_headroom_bps BETWEEN 10000
        AND 100000
        AND base_fee_headroom_bps BETWEEN 10000
        AND 100000
        AND slow_fee_multiplier_bps BETWEEN 10000
        AND 100000
        AND normal_fee_multiplier_bps BETWEEN 10000
        AND 100000
        AND fast_fee_multiplier_bps BETWEEN 10000
        AND 100000
        AND slow_fee_multiplier_bps <= normal_fee_multiplier_bps
        AND normal_fee_multiplier_bps <= fast_fee_multiplier_bps
    ),
    CONSTRAINT ck_evm_fee_policies_revision CHECK (revision > 0),
    CONSTRAINT fk_evm_fee_policies_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT
);

GRANT SELECT, INSERT ON public.evm_fee_policies TO fiatless_runtime;
GRANT SELECT ON public.evm_fee_policies TO fiatless_admin;

CREATE TABLE public.evm_nonce_consumption_proofs (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    blockchain_id uuid NOT NULL,
    address text NOT NULL,
    nonce numeric NOT NULL,
    block_id uuid NOT NULL,
    block_position bigint NOT NULL,
    block_hash text NOT NULL,
    account_nonce numeric NOT NULL,
    provider text NOT NULL,
    observed_by text NOT NULL,
    observed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    followed_reorg_depth bigint NOT NULL DEFAULT 0,
    CONSTRAINT evm_nonce_consumption_proofs_pkey PRIMARY KEY (id),
    CONSTRAINT uq_evm_nonce_consumption_proofs_block UNIQUE (blockchain_id, address, nonce, block_id),
    CONSTRAINT ck_evm_nonce_consumption_proofs_address CHECK (address ~ '^0x[0-9a-f]{40}$'),
    CONSTRAINT ck_evm_nonce_consumption_proofs_block CHECK (block_position >= 0 AND btrim(block_hash) <> ''),
    CONSTRAINT ck_evm_nonce_consumption_proofs_depth CHECK (followed_reorg_depth >= 0),
    CONSTRAINT ck_evm_nonce_consumption_proofs_nonce CHECK (
        nonce >= (0)::numeric
        AND trunc(nonce) = nonce
        AND account_nonce > nonce
        AND trunc(account_nonce) = account_nonce
        AND account_nonce <= '18446744073709551615'::numeric
    ),
    CONSTRAINT ck_evm_nonce_consumption_proofs_observer CHECK (btrim(provider) <> '' AND btrim(observed_by) <> ''),
    CONSTRAINT fk_evm_nonce_consumption_proofs_block FOREIGN KEY (block_id, blockchain_id)
        REFERENCES public.chain_blocks (id, blockchain_id),
    CONSTRAINT fk_evm_nonce_consumption_proofs_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id)
);

CREATE INDEX idx_evm_nonce_consumption_proofs_block ON public.evm_nonce_consumption_proofs (block_id);

GRANT SELECT, INSERT ON public.evm_nonce_consumption_proofs TO fiatless_runtime;

CREATE TABLE public.evm_nonce_gap_fills (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    blockchain_id uuid NOT NULL,
    address text NOT NULL,
    nonce numeric NOT NULL,
    withdrawal_id uuid NOT NULL,
    status text NOT NULL DEFAULT 'requested',
    refusal_code text,
    tx_hash text,
    signed_transaction_bytes bytea,
    requested_by text NOT NULL,
    reason text NOT NULL,
    audit_event_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT evm_nonce_gap_fills_pkey PRIMARY KEY (id),
    CONSTRAINT ck_evm_nonce_gap_fills_address CHECK (address ~ '^0x[0-9a-f]{40}$'),
    CONSTRAINT ck_evm_nonce_gap_fills_lifecycle CHECK (
        (
            status = 'requested'
            AND refusal_code IS NULL
            AND tx_hash IS NULL
            AND signed_transaction_bytes IS NULL
        )
        OR (
            status IN ('signed', 'filled')
            AND refusal_code IS NULL
            AND tx_hash IS NOT NULL
            AND tx_hash ~ '^0x[0-9a-f]{64}$'
            AND signed_transaction_bytes IS NOT NULL
        )
        OR (
            status = 'refused'
            AND refusal_code IS NOT NULL
            AND refusal_code ~ '^[a-z][a-z_]{0,99}$'
            AND tx_hash IS NULL
            AND signed_transaction_bytes IS NULL
        )
    ),
    CONSTRAINT ck_evm_nonce_gap_fills_nonce CHECK (nonce >= (0)::numeric AND trunc(nonce) = nonce AND nonce < '18446744073709551615'::numeric),
    CONSTRAINT ck_evm_nonce_gap_fills_request CHECK (btrim(requested_by) <> '' AND btrim(reason) <> ''),
    CONSTRAINT fk_evm_nonce_gap_fills_audit_event FOREIGN KEY (audit_event_id)
        REFERENCES public.audit_events (id),
    CONSTRAINT fk_evm_nonce_gap_fills_withdrawal FOREIGN KEY (withdrawal_id, blockchain_id)
        REFERENCES public.withdrawals (id, blockchain_id)
);

CREATE UNIQUE INDEX uq_evm_nonce_gap_fills_live ON public.evm_nonce_gap_fills (blockchain_id, address, nonce)
    WHERE status <> 'refused';

GRANT SELECT, INSERT ON public.evm_nonce_gap_fills TO fiatless_runtime;
GRANT UPDATE (status, refusal_code, tx_hash, signed_transaction_bytes, updated_at) ON public.evm_nonce_gap_fills TO fiatless_runtime;

CREATE TABLE public.evm_nonce_proof_retirements (
    proof_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    block_id uuid NOT NULL,
    block_position bigint NOT NULL,
    block_hash text NOT NULL,
    account_nonce numeric NOT NULL,
    provider text NOT NULL,
    retired_by text NOT NULL,
    retired_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT evm_nonce_proof_retirements_pkey PRIMARY KEY (proof_id),
    CONSTRAINT ck_evm_nonce_proof_retirements_answer CHECK (
        block_position >= 0
        AND btrim(block_hash) <> ''
        AND account_nonce >= (0)::numeric
        AND trunc(account_nonce) = account_nonce
    ),
    CONSTRAINT ck_evm_nonce_proof_retirements_observer CHECK (btrim(provider) <> '' AND btrim(retired_by) <> ''),
    CONSTRAINT fk_evm_nonce_proof_retirements_block FOREIGN KEY (block_id, blockchain_id)
        REFERENCES public.chain_blocks (id, blockchain_id),
    CONSTRAINT fk_evm_nonce_proof_retirements_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id),
    CONSTRAINT fk_evm_nonce_proof_retirements_proof FOREIGN KEY (proof_id)
        REFERENCES public.evm_nonce_consumption_proofs (id)
);

CREATE INDEX idx_evm_nonce_proof_retirements_block ON public.evm_nonce_proof_retirements (block_id);

GRANT SELECT, INSERT ON public.evm_nonce_proof_retirements TO fiatless_runtime;

CREATE TABLE public.evm_treasury_nonce_drifts (
    blockchain_id uuid NOT NULL,
    address text NOT NULL,
    pending_nonce numeric NOT NULL,
    next_nonce numeric NOT NULL,
    observed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT evm_treasury_nonce_drifts_pkey PRIMARY KEY (blockchain_id, address),
    CONSTRAINT ck_evm_treasury_nonce_drifts_address CHECK (address ~ '^0x[0-9a-f]{40}$'),
    CONSTRAINT ck_evm_treasury_nonce_drifts_nonces CHECK (
        next_nonce >= (0)::numeric
        AND trunc(next_nonce) = next_nonce
        AND pending_nonce > next_nonce
        AND trunc(pending_nonce) = pending_nonce
        AND pending_nonce <= '18446744073709551615'::numeric
    ),
    CONSTRAINT fk_evm_treasury_nonce_drifts_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id)
);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.evm_treasury_nonce_drifts TO fiatless_runtime;

CREATE TABLE public.history_backfill_jobs (
    id uuid NOT NULL,
    wallet_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    provider text NOT NULL,
    stream text NOT NULL,
    generation bigint NOT NULL DEFAULT 1,
    frozen_upper_boundary jsonb NOT NULL,
    opaque_cursor jsonb NOT NULL DEFAULT '{}'::jsonb,
    allowlist_revision bigint NOT NULL,
    status text NOT NULL DEFAULT 'pending',
    attempt_count integer NOT NULL DEFAULT 0,
    max_attempts integer NOT NULL DEFAULT 10,
    next_attempt_at timestamptz DEFAULT CURRENT_TIMESTAMP,
    lease_owner text,
    lease_acquired_at timestamptz,
    lease_expires_at timestamptz,
    last_error text,
    last_error_at timestamptz,
    completed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deposit_wallet_id uuid,
    delivery_count bigint NOT NULL DEFAULT 0,
    CONSTRAINT history_backfill_jobs_pkey PRIMARY KEY (id),
    CONSTRAINT uq_history_backfill_job_generation UNIQUE (wallet_id, provider, stream, generation),
    CONSTRAINT uq_history_backfill_jobs_id_deposit_blockchain UNIQUE (id, deposit_wallet_id, blockchain_id),
    CONSTRAINT ck_history_backfill_jobs_allowlist_revision_positive CHECK (allowlist_revision > 0),
    CONSTRAINT ck_history_backfill_jobs_attempt_count_not_negative CHECK (attempt_count >= 0),
    CONSTRAINT ck_history_backfill_jobs_attempts CHECK (attempt_count <= max_attempts),
    CONSTRAINT ck_history_backfill_jobs_boundary CHECK (frozen_upper_boundary IS NULL OR jsonb_typeof(frozen_upper_boundary) = 'object'),
    CONSTRAINT ck_history_backfill_jobs_completed_boundary CHECK (status <> 'completed' OR frozen_upper_boundary IS NOT NULL),
    CONSTRAINT ck_history_backfill_jobs_completed_not_before_created CHECK (completed_at IS NULL OR completed_at >= created_at),
    CONSTRAINT ck_history_backfill_jobs_delivery_count_not_negative CHECK (delivery_count >= 0),
    CONSTRAINT ck_history_backfill_jobs_error CHECK (
        (last_error IS NULL AND last_error_at IS NULL)
        OR (last_error IS NOT NULL AND btrim(last_error) <> '' AND last_error_at IS NOT NULL)
    ),
    CONSTRAINT ck_history_backfill_jobs_generation_positive CHECK (generation > 0),
    CONSTRAINT ck_history_backfill_jobs_last_error_not_before_created CHECK (last_error_at IS NULL OR last_error_at >= created_at),
    CONSTRAINT ck_history_backfill_jobs_lease CHECK (
        (
            status = 'running'
            AND lease_owner IS NOT NULL
            AND btrim(lease_owner) <> ''
            AND lease_acquired_at IS NOT NULL
            AND lease_expires_at IS NOT NULL
            AND lease_expires_at > lease_acquired_at
        )
        OR (
            status <> 'running'
            AND lease_owner IS NULL
            AND lease_acquired_at IS NULL
            AND lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_history_backfill_jobs_max_attempts_positive CHECK (max_attempts > 0),
    CONSTRAINT ck_history_backfill_jobs_provider_not_blank CHECK (btrim(provider) <> ''),
    CONSTRAINT ck_history_backfill_jobs_retry CHECK ((status = 'pending' AND next_attempt_at IS NOT NULL) OR status <> 'pending'),
    CONSTRAINT ck_history_backfill_jobs_status CHECK (status IN ('pending', 'running', 'completed', 'failed', 'cancelled')),
    CONSTRAINT ck_history_backfill_jobs_stream_not_blank CHECK (btrim(stream) <> ''),
    CONSTRAINT ck_history_backfill_jobs_terminal CHECK (
        (status IN ('completed', 'failed', 'cancelled') AND completed_at IS NOT NULL)
        OR (status NOT IN ('completed', 'failed', 'cancelled') AND completed_at IS NULL)
    ),
    CONSTRAINT fk_history_backfill_jobs_allowlist FOREIGN KEY (blockchain_id, allowlist_revision)
        REFERENCES public.asset_allowlist_revisions (blockchain_id, revision) ON DELETE RESTRICT,
    CONSTRAINT fk_history_backfill_jobs_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT,
    CONSTRAINT fk_history_backfill_jobs_deposit_wallet FOREIGN KEY (deposit_wallet_id, blockchain_id)
        REFERENCES public.deposit_wallets (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_history_backfill_jobs_wallet FOREIGN KEY (wallet_id)
        REFERENCES public.wallets (id) ON DELETE RESTRICT
);
COMMENT ON COLUMN public.history_backfill_jobs.frozen_upper_boundary IS
    'Chain-adapter boundary captured once and never advanced by historical paging.';
COMMENT ON COLUMN public.history_backfill_jobs.opaque_cursor IS
    'Provider-owned JSONB resume state; shared job infrastructure must round-trip it unchanged.';
COMMENT ON COLUMN public.history_backfill_jobs.attempt_count IS
    'Consecutive failed deliveries. A successful page resets this value to zero.';
COMMENT ON COLUMN public.history_backfill_jobs.delivery_count IS
    'Total claimed page deliveries; unlike attempt_count this value is never an exhaustion '
    'budget.';

CREATE INDEX idx_history_backfill_jobs_completed ON public.history_backfill_jobs (blockchain_id, completed_at)
    WHERE status = 'completed';
CREATE INDEX idx_history_backfill_jobs_expired_lease ON public.history_backfill_jobs (lease_expires_at, id)
    WHERE status = 'running';
CREATE INDEX idx_history_backfill_jobs_ready ON public.history_backfill_jobs (blockchain_id, provider, stream, next_attempt_at, created_at, id)
    WHERE status = 'pending';
CREATE INDEX idx_history_backfill_jobs_wallet ON public.history_backfill_jobs (wallet_id, created_at DESC);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.history_backfill_jobs TO fiatless_runtime;

CREATE TABLE public.history_backfill_job_assets (
    history_backfill_job_id uuid NOT NULL,
    deposit_wallet_id uuid,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    CONSTRAINT history_backfill_job_assets_pkey PRIMARY KEY (history_backfill_job_id, chain_asset_id),
    CONSTRAINT fk_history_job_assets_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_history_job_assets_job FOREIGN KEY (history_backfill_job_id, deposit_wallet_id, blockchain_id)
        REFERENCES public.history_backfill_jobs (id, deposit_wallet_id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_history_job_assets_requested_snapshot FOREIGN KEY (deposit_wallet_id, chain_asset_id, blockchain_id)
        REFERENCES public.deposit_wallet_requested_assets (deposit_wallet_id, chain_asset_id, blockchain_id) ON DELETE RESTRICT
);

CREATE INDEX idx_history_job_assets_asset ON public.history_backfill_job_assets (blockchain_id, chain_asset_id, history_backfill_job_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.history_backfill_job_assets TO fiatless_runtime;

CREATE TABLE public.idempotency_keys (
    id uuid NOT NULL,
    idempotency_key text NOT NULL,
    operation text NOT NULL,
    request_hash bytea NOT NULL,
    resource_id uuid,
    response_status integer,
    response_headers jsonb,
    response_body jsonb,
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT idempotency_keys_pkey PRIMARY KEY (id),
    CONSTRAINT uq_idempotency_keys_key UNIQUE (idempotency_key, operation),
    CONSTRAINT ck_idempotency_keys_expires_after_created CHECK (expires_at > created_at),
    CONSTRAINT ck_idempotency_keys_idempotency_key_length CHECK (char_length(idempotency_key) <= 255),
    CONSTRAINT ck_idempotency_keys_idempotency_key_not_blank CHECK (btrim(idempotency_key) <> ''),
    CONSTRAINT ck_idempotency_keys_operation_not_blank CHECK (btrim(operation) <> ''),
    CONSTRAINT ck_idempotency_keys_request_hash_32_bytes CHECK (octet_length(request_hash) = 32),
    CONSTRAINT ck_idempotency_keys_response_headers CHECK (response_headers IS NULL OR jsonb_typeof(response_headers) = 'object'),
    CONSTRAINT ck_idempotency_keys_state CHECK (
        (response_status IS NULL AND response_headers IS NULL AND response_body IS NULL)
        OR (
            response_status IS NOT NULL
            AND response_status >= 200
            AND response_status <= 399
            AND response_headers IS NOT NULL
            AND response_body IS NOT NULL
        )
    )
);

CREATE INDEX idx_idempotency_keys_expiry ON public.idempotency_keys (expires_at, id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.idempotency_keys TO fiatless_runtime;

CREATE TABLE public.lane_item_quarantine (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    lane text NOT NULL,
    item_id uuid NOT NULL,
    chain_asset_id uuid,
    blockchain_id uuid NOT NULL,
    failure_code text NOT NULL,
    consecutive_failures integer NOT NULL,
    first_failed_at timestamptz NOT NULL,
    quarantined_at timestamptz,
    CONSTRAINT lane_item_quarantine_pkey PRIMARY KEY (id),
    CONSTRAINT uq_lane_item_quarantine_item UNIQUE NULLS NOT DISTINCT (lane, item_id, chain_asset_id),
    CONSTRAINT ck_lane_item_quarantine_asset CHECK ((chain_asset_id IS NOT NULL) = (lane IN ('sweep_planning', 'sweep_item'))),
    CONSTRAINT ck_lane_item_quarantine_code CHECK (btrim(failure_code) <> '' AND length(failure_code) <= 128),
    CONSTRAINT ck_lane_item_quarantine_failures CHECK (consecutive_failures > 0),
    CONSTRAINT ck_lane_item_quarantine_lane CHECK (lane IN ('payout', 'reconciliation', 'sweep_planning', 'sweep_item', 'history')),
    CONSTRAINT ck_lane_item_quarantine_times CHECK (quarantined_at IS NULL OR quarantined_at >= first_failed_at),
    CONSTRAINT fk_lane_item_quarantine_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT fk_lane_item_quarantine_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id)
);

CREATE INDEX idx_lane_item_quarantine_cases ON public.lane_item_quarantine (quarantined_at, id)
    WHERE quarantined_at IS NOT NULL;

GRANT SELECT, INSERT, UPDATE, DELETE ON public.lane_item_quarantine TO fiatless_runtime;
GRANT SELECT, DELETE ON public.lane_item_quarantine TO fiatless_admin;

CREATE TABLE public.late_work_addresses (
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    address text NOT NULL,
    generation uuid NOT NULL DEFAULT gen_random_uuid(),
    CONSTRAINT late_work_addresses_pkey PRIMARY KEY (blockchain_id, chain_asset_id, address),
    CONSTRAINT fk_late_work_addresses_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id) ON DELETE CASCADE
);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.late_work_addresses TO fiatless_runtime;

CREATE TABLE public.late_work_transactions (
    chain_transaction_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    held boolean NOT NULL DEFAULT false,
    queued_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT late_work_transactions_pkey PRIMARY KEY (chain_transaction_id),
    CONSTRAINT fk_late_work_transactions_transaction FOREIGN KEY (chain_transaction_id)
        REFERENCES public.chain_transactions (id) ON DELETE CASCADE
);

CREATE INDEX idx_late_work_transactions_queue ON public.late_work_transactions (blockchain_id, queued_at, chain_transaction_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.late_work_transactions TO fiatless_runtime;

CREATE TABLE public.ledger_account_balances (
    ledger_account_id uuid NOT NULL,
    posted numeric NOT NULL,
    CONSTRAINT ledger_account_balances_pkey PRIMARY KEY (ledger_account_id),
    CONSTRAINT fk_ledger_account_balances_ledger_account FOREIGN KEY (ledger_account_id)
        REFERENCES public.ledger_accounts (id) ON DELETE RESTRICT
);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.ledger_account_balances TO fiatless_runtime;

CREATE TABLE public.ledger_chain_transaction_roles (
    chain_transaction_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    role text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT ledger_chain_transaction_roles_pkey PRIMARY KEY (chain_transaction_id, role),
    CONSTRAINT ck_ledger_chain_transaction_roles_role CHECK (role IN ('deposit', 'withdrawal', 'sweep')),
    CONSTRAINT fk_ledger_chain_transaction_roles_transaction FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES public.chain_transactions (id, blockchain_id) ON DELETE RESTRICT
);
COMMENT ON TABLE public.ledger_chain_transaction_roles IS 'Append-only multi-role ledger visibility.';

CREATE INDEX idx_ledger_chain_transaction_roles_listing ON public.ledger_chain_transaction_roles (created_at DESC, chain_transaction_id DESC, role);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.ledger_chain_transaction_roles TO fiatless_runtime;

CREATE TABLE public.market_rate_provider_polls (
    provider text NOT NULL,
    fence bigint NOT NULL,
    lease_expires_at timestamptz,
    next_poll_at timestamptz NOT NULL,
    last_attempt_at timestamptz NOT NULL,
    last_success_at timestamptz,
    last_error_code text,
    last_coin_code text,
    consecutive_failures integer NOT NULL DEFAULT 0,
    CONSTRAINT market_rate_provider_polls_pkey PRIMARY KEY (provider),
    CONSTRAINT ck_market_rate_provider_polls_consecutive_failures_not_negative CHECK (consecutive_failures >= 0),
    CONSTRAINT ck_market_rate_provider_polls_fence_positive CHECK (fence > 0),
    CONSTRAINT ck_market_rate_provider_polls_last_coin_code_length CHECK (last_coin_code IS NULL OR (length(last_coin_code) >= 1 AND length(last_coin_code) <= 128)),
    CONSTRAINT ck_market_rate_provider_polls_last_error_code_format CHECK (last_error_code IS NULL OR last_error_code ~ '^[a-z][a-z0-9_]{0,63}$'),
    CONSTRAINT ck_market_rate_provider_polls_last_success_at_finite CHECK (last_success_at IS NULL OR isfinite(last_success_at)),
    CONSTRAINT ck_market_rate_provider_polls_lease_after_attempt CHECK (
        lease_expires_at IS NULL
        OR (isfinite(lease_expires_at) AND lease_expires_at > last_attempt_at)
    ),
    CONSTRAINT ck_market_rate_provider_polls_next_poll_not_before_attempt CHECK (next_poll_at >= last_attempt_at),
    CONSTRAINT ck_market_rate_provider_polls_provider CHECK (provider IN ('kraken', 'bitfinex', 'bitstamp', 'gemini', 'btse')),
    CONSTRAINT ck_market_rate_provider_polls_times_finite CHECK (isfinite(next_poll_at) AND isfinite(last_attempt_at))
);

GRANT SELECT, INSERT, UPDATE ON public.market_rate_provider_polls TO fiatless_runtime;
GRANT SELECT ON public.market_rate_provider_polls TO fiatless_admin;

CREATE TABLE public.market_rate_observations (
    coin_id uuid NOT NULL,
    provider text NOT NULL,
    instrument text NOT NULL,
    price numeric NOT NULL,
    source_updated_at timestamptz,
    received_at timestamptz NOT NULL,
    CONSTRAINT market_rate_observations_pkey PRIMARY KEY (coin_id, provider),
    CONSTRAINT ck_market_rate_observations_instrument_length CHECK (btrim(instrument) <> '' AND length(instrument) <= 128),
    CONSTRAINT ck_market_rate_observations_price_positive CHECK (
        price > (0)::numeric
        AND price <> ALL (ARRAY['NaN'::numeric, 'Infinity'::numeric, '-Infinity'::numeric])
    ),
    CONSTRAINT ck_market_rate_observations_received_at_finite CHECK (isfinite(received_at)),
    CONSTRAINT ck_market_rate_observations_source_not_after_received CHECK (
        source_updated_at IS NULL
        OR (
            isfinite(source_updated_at)
            AND source_updated_at <= (received_at + '00:01:00'::interval)
        )
    ),
    CONSTRAINT fk_market_rate_observations_coin FOREIGN KEY (coin_id)
        REFERENCES public.coins (id) ON DELETE CASCADE,
    CONSTRAINT fk_market_rate_observations_provider FOREIGN KEY (provider)
        REFERENCES public.market_rate_provider_polls (provider)
);

GRANT SELECT, INSERT, UPDATE ON public.market_rate_observations TO fiatless_runtime;
GRANT SELECT ON public.market_rate_observations TO fiatless_admin;

CREATE TABLE public.market_rate_source_states (
    coin_id uuid NOT NULL,
    provider text NOT NULL,
    enabled boolean NOT NULL,
    reason text,
    observed_price numeric,
    peer_median numeric,
    deviation_bps integer,
    changed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    changed_by text NOT NULL,
    peer_count integer,
    recovering_since timestamptz,
    CONSTRAINT market_rate_source_states_pkey PRIMARY KEY (coin_id, provider),
    CONSTRAINT ck_market_rate_source_states_provider CHECK (provider IN ('kraken', 'bitfinex', 'bitstamp', 'gemini', 'btse')),
    CONSTRAINT market_rate_source_states_changed_at_finite CHECK (isfinite(changed_at)),
    CONSTRAINT market_rate_source_states_changed_by_identity CHECK (changed_by = 'collector' OR changed_by ~ '^operator:[!-~]{1,64}$'),
    CONSTRAINT market_rate_source_states_deviation_is_a_distance CHECK (deviation_bps IS NULL OR deviation_bps >= 0),
    CONSTRAINT market_rate_source_states_disabled_states_a_reason CHECK (enabled OR reason IS NOT NULL),
    CONSTRAINT market_rate_source_states_enabled_carries_no_evidence CHECK (NOT enabled OR observed_price IS NULL),
    CONSTRAINT market_rate_source_states_evidence_is_whole CHECK (
        (observed_price IS NULL) = (peer_median IS NULL)
        AND (peer_median IS NULL) = (deviation_bps IS NULL)
        AND (deviation_bps IS NULL) = (peer_count IS NULL)
    ),
    CONSTRAINT market_rate_source_states_observed_price_usable CHECK (
        observed_price IS NULL
        OR (
            observed_price > (0)::numeric
            AND observed_price <> ALL (ARRAY['NaN'::numeric, 'Infinity'::numeric, '-Infinity'::numeric])
        )
    ),
    CONSTRAINT market_rate_source_states_only_a_collector_outlier_returns CHECK (
        recovering_since IS NULL
        OR (NOT enabled AND changed_by = 'collector' AND NOT (reason IS DISTINCT FROM 'outlier'))
    ),
    CONSTRAINT market_rate_source_states_peer_count_is_a_quorum CHECK (peer_count IS NULL OR peer_count >= 3),
    CONSTRAINT market_rate_source_states_peer_median_usable CHECK (
        peer_median IS NULL
        OR (
            peer_median > (0)::numeric
            AND peer_median <> ALL (ARRAY['NaN'::numeric, 'Infinity'::numeric, '-Infinity'::numeric])
        )
    ),
    CONSTRAINT market_rate_source_states_reason_shape CHECK (reason IS NULL OR (btrim(reason) <> '' AND length(reason) <= 200)),
    CONSTRAINT market_rate_source_states_recovering_since_finite CHECK (isfinite(recovering_since)),
    CONSTRAINT fk_market_rate_source_states_coin FOREIGN KEY (coin_id)
        REFERENCES public.coins (id) ON DELETE CASCADE
);

GRANT SELECT, INSERT, UPDATE ON public.market_rate_source_states TO fiatless_runtime;
GRANT SELECT ON public.market_rate_source_states TO fiatless_admin;

CREATE TABLE public.node_read_modes (
    blockchain_id uuid NOT NULL,
    credits_per_second integer NOT NULL,
    reason text NOT NULL,
    since timestamptz NOT NULL DEFAULT clock_timestamp(),
    check_requested_at timestamptz,
    check_requested_by text,
    CONSTRAINT node_read_modes_pkey PRIMARY KEY (blockchain_id),
    CONSTRAINT ck_node_read_modes_check CHECK (
        (check_requested_at IS NULL AND check_requested_by IS NULL)
        OR (
            check_requested_at IS NOT NULL
            AND check_requested_by IS NOT NULL
            AND btrim(check_requested_by) <> ''
        )
    ),
    CONSTRAINT ck_node_read_modes_credits CHECK (credits_per_second > 0),
    CONSTRAINT ck_node_read_modes_reason CHECK (reason IN ('per_second_limit', 'daily_credits')),
    CONSTRAINT fk_node_read_modes_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id)
);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.node_read_modes TO fiatless_runtime;
GRANT SELECT ON public.node_read_modes TO fiatless_admin;
GRANT UPDATE (check_requested_at, check_requested_by) ON public.node_read_modes TO fiatless_admin;

CREATE TABLE public.outbound_reconciliation_cases (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    signed_transaction_intent_id uuid NOT NULL,
    broadcast_attempt_id uuid,
    generation bigint NOT NULL DEFAULT 1,
    reason_code text NOT NULL,
    status text NOT NULL DEFAULT 'pending',
    attempt_count integer NOT NULL DEFAULT 0,
    max_attempts integer NOT NULL DEFAULT 20,
    next_attempt_at timestamptz DEFAULT CURRENT_TIMESTAMP,
    last_attempt_at timestamptz,
    lease_owner text,
    lease_acquired_at timestamptz,
    lease_expires_at timestamptz,
    lease_fencing_token bigint NOT NULL DEFAULT 0,
    last_safe_error_code text,
    last_error_at timestamptz,
    safe_context jsonb NOT NULL DEFAULT '{}'::jsonb,
    attention_reason_code text,
    attention_requested_at timestamptz,
    resolution_code text,
    resolution_actor_id text,
    resolution_audit_event_id uuid,
    resolved_at timestamptz,
    created_by text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT outbound_reconciliation_cases_pkey PRIMARY KEY (id),
    CONSTRAINT uq_outbound_reconciliation_attempt_owner UNIQUE (id, signed_transaction_intent_id, withdrawal_id, blockchain_id),
    CONSTRAINT uq_outbound_reconciliation_generation UNIQUE (signed_transaction_intent_id, generation),
    CONSTRAINT ck_outbound_reconciliation_attempts CHECK (attempt_count <= max_attempts),
    CONSTRAINT ck_outbound_reconciliation_attention CHECK (
        (
            attention_reason_code IS NULL
            AND attention_requested_at IS NULL
            AND status <> 'operator_attention'
        )
        OR (
            attention_reason_code IS NOT NULL
            AND btrim(attention_reason_code) <> ''
            AND attention_requested_at IS NOT NULL
            AND status IN ('operator_attention', 'resolved', 'cancelled')
        )
    ),
    CONSTRAINT ck_outbound_reconciliation_cases_attempt_count_not_negative CHECK (attempt_count >= 0),
    CONSTRAINT ck_outbound_reconciliation_cases_attempt_not_before_created CHECK (last_attempt_at IS NULL OR last_attempt_at >= created_at),
    CONSTRAINT ck_outbound_reconciliation_cases_attention_not_before_created CHECK (attention_requested_at IS NULL OR attention_requested_at >= created_at),
    CONSTRAINT ck_outbound_reconciliation_cases_created_by_not_blank CHECK (btrim(created_by) <> ''),
    CONSTRAINT ck_outbound_reconciliation_cases_generation_positive CHECK (generation > 0),
    CONSTRAINT ck_outbound_reconciliation_cases_last_error_not_before_created CHECK (last_error_at IS NULL OR last_error_at >= created_at),
    CONSTRAINT ck_outbound_reconciliation_cases_lease_token_not_negative CHECK (lease_fencing_token >= 0),
    CONSTRAINT ck_outbound_reconciliation_cases_max_attempts_positive CHECK (max_attempts > 0),
    CONSTRAINT ck_outbound_reconciliation_cases_reason_code_not_blank CHECK (btrim(reason_code) <> ''),
    CONSTRAINT ck_outbound_reconciliation_cases_resolved_not_before_created CHECK (resolved_at IS NULL OR resolved_at >= created_at),
    CONSTRAINT ck_outbound_reconciliation_cases_safe_context_object CHECK (jsonb_typeof(safe_context) = 'object'),
    CONSTRAINT ck_outbound_reconciliation_cases_status CHECK (status IN ('pending', 'running', 'retry', 'operator_attention', 'resolved', 'cancelled')),
    CONSTRAINT ck_outbound_reconciliation_cases_updated_not_before_created CHECK (updated_at >= created_at),
    CONSTRAINT ck_outbound_reconciliation_error CHECK (
        (last_safe_error_code IS NULL AND last_error_at IS NULL)
        OR (
            last_safe_error_code IS NOT NULL
            AND btrim(last_safe_error_code) <> ''
            AND last_error_at IS NOT NULL
        )
    ),
    CONSTRAINT ck_outbound_reconciliation_lease CHECK (
        (
            status = 'running'
            AND lease_owner IS NOT NULL
            AND btrim(lease_owner) <> ''
            AND lease_acquired_at IS NOT NULL
            AND lease_expires_at IS NOT NULL
            AND lease_expires_at > lease_acquired_at
            AND lease_fencing_token > 0
        )
        OR (
            status <> 'running'
            AND lease_owner IS NULL
            AND lease_acquired_at IS NULL
            AND lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_outbound_reconciliation_queue CHECK (
        (status IN ('pending', 'retry') AND next_attempt_at IS NOT NULL)
        OR (status NOT IN ('pending', 'retry') AND next_attempt_at IS NULL)
    ),
    CONSTRAINT ck_outbound_reconciliation_resolution CHECK (
        (
            status IN ('resolved', 'cancelled')
            AND resolution_code IS NOT NULL
            AND btrim(resolution_code) <> ''
            AND resolution_actor_id IS NOT NULL
            AND btrim(resolution_actor_id) <> ''
            AND resolved_at IS NOT NULL
        )
        OR (
            status NOT IN ('resolved', 'cancelled')
            AND resolution_code IS NULL
            AND resolution_actor_id IS NULL
            AND resolution_audit_event_id IS NULL
            AND resolved_at IS NULL
        )
    ),
    CONSTRAINT fk_outbound_reconciliation_cases_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT,
    CONSTRAINT fk_outbound_reconciliation_cases_resolution_audit FOREIGN KEY (resolution_audit_event_id)
        REFERENCES public.audit_events (id) ON DELETE RESTRICT,
    CONSTRAINT fk_outbound_reconciliation_intent FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id)
        REFERENCES public.signed_transaction_intents (id, withdrawal_id, blockchain_id) ON DELETE RESTRICT
);
COMMENT ON TABLE public.outbound_reconciliation_cases IS
    'Durable crash/ambiguous-broadcast reconciliation with explicit operator-attention lifecycle.';

CREATE INDEX idx_outbound_reconciliation_attention ON public.outbound_reconciliation_cases (attention_requested_at, id)
    WHERE status = 'operator_attention';
CREATE INDEX idx_outbound_reconciliation_expired_lease ON public.outbound_reconciliation_cases (lease_expires_at, id)
    WHERE status = 'running';
CREATE INDEX idx_outbound_reconciliation_ready ON public.outbound_reconciliation_cases (next_attempt_at, created_at, id)
    WHERE status IN ('pending', 'retry');

GRANT SELECT, INSERT, UPDATE, DELETE ON public.outbound_reconciliation_cases TO fiatless_runtime;
GRANT SELECT ON public.outbound_reconciliation_cases TO fiatless_admin;

CREATE TABLE public.outbound_broadcast_attempts (
    id uuid NOT NULL,
    signed_transaction_intent_id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    attempt_number integer NOT NULL,
    attempt_token uuid NOT NULL,
    withdrawal_fencing_token bigint NOT NULL,
    provider text NOT NULL,
    worker_id text NOT NULL,
    status text NOT NULL DEFAULT 'started',
    provider_reference text,
    safe_error_code text,
    safe_context jsonb NOT NULL DEFAULT '{}'::jsonb,
    started_at timestamptz NOT NULL,
    completed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    reconciliation_case_id uuid,
    reconciliation_fencing_token bigint,
    CONSTRAINT outbound_broadcast_attempts_pkey PRIMARY KEY (id),
    CONSTRAINT outbound_broadcast_attempts_attempt_token_key UNIQUE (attempt_token),
    CONSTRAINT uq_outbound_broadcast_attempt_number UNIQUE (signed_transaction_intent_id, attempt_number),
    CONSTRAINT uq_outbound_broadcast_attempts_identity UNIQUE (id, signed_transaction_intent_id),
    CONSTRAINT ck_outbound_broadcast_attempt_result CHECK (
        (
            status = 'started'
            AND completed_at IS NULL
            AND provider_reference IS NULL
            AND safe_error_code IS NULL
        )
        OR (
            status = 'accepted'
            AND completed_at IS NOT NULL
            AND provider_reference IS NOT NULL
            AND btrim(provider_reference) <> ''
            AND safe_error_code IS NULL
        )
        OR (
            status IN ('rejected', 'ambiguous')
            AND completed_at IS NOT NULL
            AND safe_error_code IS NOT NULL
            AND btrim(safe_error_code) <> ''
        )
    ),
    CONSTRAINT ck_outbound_broadcast_attempts_attempt_number_positive CHECK (attempt_number > 0),
    CONSTRAINT ck_outbound_broadcast_attempts_completed_not_before_started CHECK (completed_at IS NULL OR completed_at >= started_at),
    CONSTRAINT ck_outbound_broadcast_attempts_provider_not_blank CHECK (btrim(provider) <> ''),
    CONSTRAINT ck_outbound_broadcast_attempts_reconciliation_owner CHECK (
        (reconciliation_case_id IS NULL AND reconciliation_fencing_token IS NULL)
        OR (
            reconciliation_case_id IS NOT NULL
            AND reconciliation_fencing_token IS NOT NULL
            AND reconciliation_fencing_token > 0
        )
    ),
    CONSTRAINT ck_outbound_broadcast_attempts_safe_context_object CHECK (jsonb_typeof(safe_context) = 'object'),
    CONSTRAINT ck_outbound_broadcast_attempts_started_within_skew CHECK (started_at >= (created_at - '00:10:00'::interval)),
    CONSTRAINT ck_outbound_broadcast_attempts_status CHECK (status IN ('started', 'accepted', 'rejected', 'ambiguous')),
    CONSTRAINT ck_outbound_broadcast_attempts_updated_not_before_created CHECK (updated_at >= created_at),
    CONSTRAINT ck_outbound_broadcast_attempts_withdrawal_token_positive CHECK (withdrawal_fencing_token > 0),
    CONSTRAINT ck_outbound_broadcast_attempts_worker_id_not_blank CHECK (btrim(worker_id) <> ''),
    CONSTRAINT fk_outbound_broadcast_attempts_intent FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id)
        REFERENCES public.signed_transaction_intents (id, withdrawal_id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_outbound_broadcast_attempts_reconciliation FOREIGN KEY (reconciliation_case_id, signed_transaction_intent_id, withdrawal_id, blockchain_id)
        REFERENCES public.outbound_reconciliation_cases (id, signed_transaction_intent_id, withdrawal_id, blockchain_id) ON DELETE RESTRICT
);
COMMENT ON COLUMN public.outbound_broadcast_attempts.reconciliation_case_id IS
    'When non-NULL, this exact-byte attempt is owned by a matching RUNNING fenced reconciliation '
    'case.';

CREATE INDEX idx_outbound_broadcast_attempts_reconciliation ON public.outbound_broadcast_attempts (reconciliation_case_id, reconciliation_fencing_token, attempt_number)
    WHERE reconciliation_case_id IS NOT NULL;
CREATE INDEX idx_outbound_broadcast_attempts_started ON public.outbound_broadcast_attempts (started_at, id)
    WHERE status = 'started';
CREATE INDEX idx_outbound_broadcast_attempts_withdrawal ON public.outbound_broadcast_attempts (withdrawal_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.outbound_broadcast_attempts TO fiatless_runtime;

CREATE TABLE public.outbound_canonical_reorg_cases (
    id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    signed_transaction_intent_id uuid NOT NULL,
    generation bigint NOT NULL,
    status text NOT NULL DEFAULT 'open',
    tx_hash text NOT NULL,
    former_withdrawal_status text NOT NULL,
    former_transaction_state text NOT NULL,
    former_inclusion_block_id uuid NOT NULL,
    former_inclusion_position bigint NOT NULL,
    former_inclusion_block_hash text NOT NULL,
    audit_event_id uuid,
    reappeared_at timestamptz,
    resolved_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    superseded_reason_code text,
    CONSTRAINT outbound_canonical_reorg_cases_pkey PRIMARY KEY (id),
    CONSTRAINT uq_outbound_canonical_reorg_case_generation UNIQUE (withdrawal_id, generation),
    CONSTRAINT uq_outbound_canonical_reorg_case_scope UNIQUE (id, blockchain_id),
    CONSTRAINT ck_outbound_canonical_reorg_case_former_state CHECK (
        (
            former_transaction_state = 'detected'
            AND former_withdrawal_status IN ('broadcast', 'confirming')
        )
        OR (
            former_transaction_state = 'confirming'
            AND former_withdrawal_status IN ('broadcast', 'confirming')
        )
        OR (
            former_transaction_state = 'confirmed'
            AND former_withdrawal_status IN ('broadcast', 'confirming', 'confirmed', 'failed')
        )
    ),
    CONSTRAINT ck_outbound_canonical_reorg_case_lifecycle CHECK (
        (
            superseded_reason_code IS NULL
            AND (
                (status = 'open' AND reappeared_at IS NULL AND resolved_at IS NULL)
                OR (status = 'reappeared' AND reappeared_at IS NOT NULL AND resolved_at IS NULL)
                OR (status = 'resolved' AND resolved_at IS NOT NULL AND reappeared_at IS NOT NULL)
            )
        )
        OR (
            status = 'resolved'
            AND resolved_at IS NOT NULL
            AND reappeared_at IS NULL
            AND superseded_reason_code IS NOT NULL
            AND superseded_reason_code ~ '^[a-z][a-z0-9_]*$'
        )
    ),
    CONSTRAINT ck_outbound_canonical_reorg_cases_former_block_hash_not_blank CHECK (btrim(former_inclusion_block_hash) <> ''),
    CONSTRAINT ck_outbound_canonical_reorg_cases_former_position_not_negative CHECK (former_inclusion_position >= 0),
    CONSTRAINT ck_outbound_canonical_reorg_cases_former_transaction_state CHECK (former_transaction_state IN ('detected', 'confirming', 'confirmed')),
    CONSTRAINT ck_outbound_canonical_reorg_cases_former_withdrawal_status CHECK (former_withdrawal_status IN ('broadcast', 'confirming', 'confirmed', 'failed')),
    CONSTRAINT ck_outbound_canonical_reorg_cases_generation_positive CHECK (generation > 0),
    CONSTRAINT ck_outbound_canonical_reorg_cases_resolved_after_reappeared CHECK (resolved_at IS NULL OR reappeared_at IS NULL OR resolved_at >= reappeared_at),
    CONSTRAINT ck_outbound_canonical_reorg_cases_status CHECK (status IN ('open', 'reappeared', 'resolved')),
    CONSTRAINT ck_outbound_canonical_reorg_cases_tx_hash_not_blank CHECK (btrim(tx_hash) <> ''),
    CONSTRAINT ck_outbound_canonical_reorg_cases_updated_not_before_created CHECK (updated_at >= created_at),
    CONSTRAINT fk_outbound_canonical_reorg_case_former_block FOREIGN KEY (former_inclusion_block_id, blockchain_id)
        REFERENCES public.chain_blocks (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_outbound_canonical_reorg_case_intent FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id)
        REFERENCES public.signed_transaction_intents (id, withdrawal_id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_outbound_canonical_reorg_case_transaction FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES public.chain_transactions (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_outbound_canonical_reorg_case_withdrawal FOREIGN KEY (withdrawal_id, blockchain_id, chain_asset_id)
        REFERENCES public.withdrawals (id, blockchain_id, chain_asset_id) ON DELETE RESTRICT,
    CONSTRAINT fk_outbound_canonical_reorg_cases_audit_event FOREIGN KEY (audit_event_id)
        REFERENCES public.audit_events (id) ON DELETE RESTRICT,
    CONSTRAINT fk_outbound_canonical_reorg_cases_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT
);
COMMENT ON TABLE public.outbound_canonical_reorg_cases IS
    'Durable fail-closed overlay for an exact signed EVM withdrawal orphaned by a canonical '
    'reorg.';

CREATE INDEX idx_outbound_canonical_reorg_cases_former_block ON public.outbound_canonical_reorg_cases (former_inclusion_block_id);
CREATE INDEX idx_outbound_canonical_reorg_cases_open ON public.outbound_canonical_reorg_cases (status, created_at, id)
    WHERE status <> 'resolved';
CREATE INDEX idx_outbound_canonical_reorg_cases_transaction ON public.outbound_canonical_reorg_cases (chain_transaction_id, generation);
CREATE UNIQUE INDEX uq_outbound_canonical_reorg_case_current ON public.outbound_canonical_reorg_cases (withdrawal_id)
    WHERE status <> 'resolved';

GRANT SELECT, INSERT, UPDATE, DELETE ON public.outbound_canonical_reorg_cases TO fiatless_runtime;
GRANT SELECT ON public.outbound_canonical_reorg_cases TO fiatless_admin;

CREATE TABLE public.outbound_canonical_reorg_account_fences (
    case_id uuid NOT NULL,
    ledger_account_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    purpose text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT outbound_canonical_reorg_account_fences_pkey PRIMARY KEY (case_id, ledger_account_id, purpose),
    CONSTRAINT uq_outbound_canonical_reorg_account_fence_purpose UNIQUE (case_id, purpose),
    CONSTRAINT ck_outbound_canonical_reorg_account_fences_purpose CHECK (purpose IN ('principal', 'network_fee', 'account_rent')),
    CONSTRAINT fk_outbound_canonical_reorg_account_fence_account FOREIGN KEY (ledger_account_id, blockchain_id, chain_asset_id)
        REFERENCES public.ledger_accounts (id, blockchain_id, chain_asset_id) ON DELETE RESTRICT,
    CONSTRAINT fk_outbound_canonical_reorg_account_fence_case FOREIGN KEY (case_id, blockchain_id)
        REFERENCES public.outbound_canonical_reorg_cases (id, blockchain_id) ON DELETE RESTRICT
);
COMMENT ON TABLE public.outbound_canonical_reorg_account_fences IS
    'Append-only ownership of frozen ledger accounts by unresolved canonical reorg cases, for '
    'the holds of the case''s own signing generation.';

CREATE INDEX idx_outbound_canonical_reorg_account_fences_owner ON public.outbound_canonical_reorg_account_fences (ledger_account_id, case_id, purpose);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.outbound_canonical_reorg_account_fences TO fiatless_runtime;

CREATE TABLE public.outbound_canonical_reorg_posting_links (
    case_id uuid NOT NULL,
    posting_id uuid NOT NULL,
    role text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT outbound_canonical_reorg_posting_links_pkey PRIMARY KEY (case_id, posting_id, role),
    CONSTRAINT uq_outbound_canonical_reorg_posting_link UNIQUE (posting_id),
    CONSTRAINT ck_outbound_canonical_reorg_posting_links_role CHECK (role IN ('orphan_reversal', 'reappearance_redebit')),
    CONSTRAINT fk_outbound_canonical_reorg_posting_links_case FOREIGN KEY (case_id)
        REFERENCES public.outbound_canonical_reorg_cases (id) ON DELETE RESTRICT,
    CONSTRAINT fk_outbound_canonical_reorg_posting_links_posting FOREIGN KEY (posting_id)
        REFERENCES public.ledger_postings (id) ON DELETE RESTRICT
);
COMMENT ON TABLE public.outbound_canonical_reorg_posting_links IS
    'Append-only semantic links for settlement reversal and reversal-of-reversal re-debit chains.';

CREATE INDEX idx_outbound_canonical_reorg_posting_links_case ON public.outbound_canonical_reorg_posting_links (case_id, role, created_at, posting_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.outbound_canonical_reorg_posting_links TO fiatless_runtime;

CREATE TABLE public.outbound_fee_limit_holds (
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    held_until timestamptz NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT outbound_fee_limit_holds_pkey PRIMARY KEY (blockchain_id, chain_asset_id),
    CONSTRAINT fk_outbound_fee_limit_holds_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT fk_outbound_fee_limit_holds_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id)
);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.outbound_fee_limit_holds TO fiatless_runtime;
GRANT SELECT ON public.outbound_fee_limit_holds TO fiatless_admin;

CREATE TABLE public.outbox_events (
    id uuid NOT NULL,
    deduplication_key text NOT NULL,
    event_type text NOT NULL,
    aggregate_type text NOT NULL,
    aggregate_id text NOT NULL,
    payload jsonb NOT NULL,
    occurred_at timestamptz NOT NULL,
    published_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT outbox_events_pkey PRIMARY KEY (id),
    CONSTRAINT outbox_events_deduplication_key_key UNIQUE (deduplication_key),
    CONSTRAINT ck_outbox_events_aggregate_id_not_blank CHECK (btrim(aggregate_id) <> ''),
    CONSTRAINT ck_outbox_events_aggregate_type_not_blank CHECK (btrim(aggregate_type) <> ''),
    CONSTRAINT ck_outbox_events_deduplication_key_not_blank CHECK (btrim(deduplication_key) <> ''),
    CONSTRAINT ck_outbox_events_event_type_not_blank CHECK (btrim(event_type) <> ''),
    CONSTRAINT ck_outbox_events_payload_object CHECK (jsonb_typeof(payload) = 'object'),
    CONSTRAINT ck_outbox_events_published CHECK (published_at IS NULL OR published_at >= created_at)
);
COMMENT ON COLUMN public.outbox_events.deduplication_key IS
    'Stable domain event identity used to make transactional emission idempotent.';

CREATE INDEX idx_outbox_events_aggregate ON public.outbox_events (aggregate_type, aggregate_id, occurred_at DESC);
CREATE INDEX idx_outbox_events_ready ON public.outbox_events (occurred_at, created_at, id)
    WHERE published_at IS NULL;

GRANT SELECT, INSERT, UPDATE, DELETE ON public.outbox_events TO fiatless_runtime;

CREATE TABLE public.own_spend_verdicts (
    chain_transaction_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    sent_by_own_wallet boolean NOT NULL,
    CONSTRAINT own_spend_verdicts_pkey PRIMARY KEY (chain_transaction_id, chain_asset_id)
);

GRANT SELECT, INSERT, UPDATE ON public.own_spend_verdicts TO fiatless_runtime;

CREATE TABLE public.payout_approval_settings (
    id boolean NOT NULL DEFAULT true,
    mode text NOT NULL,
    destination_24h_usd numeric NOT NULL,
    install_hour_usd numeric NOT NULL,
    install_day_usd numeric NOT NULL,
    install_hour_payouts integer NOT NULL,
    install_day_payouts integer NOT NULL,
    changed_by text,
    changed_at timestamptz,
    CONSTRAINT payout_approval_settings_pkey PRIMARY KEY (id),
    CONSTRAINT ck_payout_approval_settings_change CHECK (
        (changed_by IS NULL AND changed_at IS NULL)
        OR (changed_by IS NOT NULL AND changed_at IS NOT NULL AND btrim(changed_by) <> '')
    ),
    CONSTRAINT ck_payout_approval_settings_limits CHECK (
        destination_24h_usd > (0)::numeric
        AND destination_24h_usd < '1000000000000000'::numeric
        AND install_hour_usd > (0)::numeric
        AND install_hour_usd < '1000000000000000'::numeric
        AND install_day_usd > (0)::numeric
        AND install_day_usd < '1000000000000000'::numeric
        AND install_hour_payouts > 0
        AND install_day_payouts > 0
    ),
    CONSTRAINT ck_payout_approval_settings_mode CHECK (mode IN ('off', 'auto', 'manual')),
    CONSTRAINT ck_payout_approval_settings_one_row CHECK (id)
);

GRANT SELECT, INSERT, UPDATE ON public.payout_approval_settings TO fiatless_runtime;
GRANT SELECT ON public.payout_approval_settings TO fiatless_admin;

CREATE TABLE public.payout_send_holds (
    singleton boolean NOT NULL DEFAULT true,
    held_by text NOT NULL,
    hold_reason text NOT NULL,
    held_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    audit_event_id uuid NOT NULL,
    CONSTRAINT payout_send_holds_pkey PRIMARY KEY (singleton),
    CONSTRAINT ck_payout_send_holds_singleton CHECK (singleton),
    CONSTRAINT ck_payout_send_holds_text CHECK (btrim(held_by) <> '' AND btrim(hold_reason) <> ''),
    CONSTRAINT fk_payout_send_holds_audit_event FOREIGN KEY (audit_event_id)
        REFERENCES public.audit_events (id)
);

GRANT SELECT, INSERT, DELETE ON public.payout_send_holds TO fiatless_runtime;

CREATE TABLE public.recovery_holds (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    cause text NOT NULL,
    restored_through timestamptz NOT NULL,
    opened_by text NOT NULL,
    open_reason text NOT NULL,
    open_audit_event_id uuid NOT NULL,
    opened_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    accepted_at timestamptz,
    CONSTRAINT recovery_holds_pkey PRIMARY KEY (id),
    CONSTRAINT ck_recovery_holds_acceptance CHECK (accepted_at IS NULL OR accepted_at >= opened_at),
    CONSTRAINT ck_recovery_holds_cause CHECK (cause IN ('declared', 'database_identity_changed')),
    CONSTRAINT ck_recovery_holds_opened CHECK (btrim(opened_by) <> '' AND btrim(open_reason) <> ''),
    CONSTRAINT fk_recovery_holds_open_audit_event FOREIGN KEY (open_audit_event_id)
        REFERENCES public.audit_events (id)
);

CREATE UNIQUE INDEX uq_recovery_holds_open ON public.recovery_holds ((true))
    WHERE accepted_at IS NULL;

GRANT SELECT, INSERT ON public.recovery_holds TO fiatless_runtime;
GRANT UPDATE (restored_through, accepted_at) ON public.recovery_holds TO fiatless_runtime;

CREATE TABLE public.recovery_index_floors (
    hold_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    restored_last_index integer NOT NULL,
    index_floor integer NOT NULL,
    audit_event_id uuid NOT NULL,
    CONSTRAINT recovery_index_floors_pkey PRIMARY KEY (hold_id, blockchain_id),
    CONSTRAINT ck_recovery_index_floors_floor CHECK (restored_last_index >= 0 AND index_floor >= restored_last_index),
    CONSTRAINT fk_recovery_index_floors_audit_event FOREIGN KEY (audit_event_id)
        REFERENCES public.audit_events (id),
    CONSTRAINT fk_recovery_index_floors_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id),
    CONSTRAINT fk_recovery_index_floors_hold FOREIGN KEY (hold_id)
        REFERENCES public.recovery_holds (id)
);

GRANT SELECT, INSERT ON public.recovery_index_floors TO fiatless_runtime;
GRANT UPDATE (index_floor, audit_event_id) ON public.recovery_index_floors TO fiatless_runtime;

CREATE TABLE public.recovery_outflow_decisions (
    chain_transaction_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    hold_id uuid NOT NULL,
    decision text NOT NULL,
    withdrawal_id uuid,
    audit_event_id uuid NOT NULL,
    CONSTRAINT recovery_outflow_decisions_pkey PRIMARY KEY (chain_transaction_id),
    CONSTRAINT ck_recovery_outflow_decisions_decision CHECK (
        (decision = 'payout' AND withdrawal_id IS NOT NULL)
        OR (decision = 'incident' AND withdrawal_id IS NULL)
    ),
    CONSTRAINT fk_recovery_outflow_decisions_audit_event FOREIGN KEY (audit_event_id)
        REFERENCES public.audit_events (id),
    CONSTRAINT fk_recovery_outflow_decisions_hold FOREIGN KEY (hold_id)
        REFERENCES public.recovery_holds (id),
    CONSTRAINT fk_recovery_outflow_decisions_transaction FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES public.chain_transactions (id, blockchain_id),
    CONSTRAINT fk_recovery_outflow_decisions_withdrawal FOREIGN KEY (withdrawal_id, blockchain_id)
        REFERENCES public.withdrawals (id, blockchain_id)
);

CREATE UNIQUE INDEX uq_recovery_outflow_decisions_withdrawal ON public.recovery_outflow_decisions (withdrawal_id)
    WHERE withdrawal_id IS NOT NULL;

GRANT SELECT, INSERT ON public.recovery_outflow_decisions TO fiatless_runtime;

CREATE TABLE public.recovery_send_readings (
    hold_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    CONSTRAINT recovery_nonce_readings_pkey PRIMARY KEY (hold_id, blockchain_id),
    CONSTRAINT fk_recovery_send_readings_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id),
    CONSTRAINT fk_recovery_send_readings_hold FOREIGN KEY (hold_id)
        REFERENCES public.recovery_holds (id)
);

GRANT SELECT, INSERT ON public.recovery_send_readings TO fiatless_runtime;

CREATE TABLE public.repeated_payout_releases (
    withdrawal_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    audit_event_id uuid NOT NULL,
    released_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT repeated_payout_releases_pkey PRIMARY KEY (withdrawal_id, chain_transaction_id),
    CONSTRAINT fk_repeated_payout_releases_audit_event FOREIGN KEY (audit_event_id)
        REFERENCES public.audit_events (id),
    CONSTRAINT fk_repeated_payout_releases_chain_transaction FOREIGN KEY (chain_transaction_id)
        REFERENCES public.chain_transactions (id),
    CONSTRAINT fk_repeated_payout_releases_withdrawal FOREIGN KEY (withdrawal_id)
        REFERENCES public.withdrawals (id)
);

GRANT SELECT, INSERT ON public.repeated_payout_releases TO fiatless_runtime;

CREATE TABLE public.retired_payout_references (
    external_id text NOT NULL,
    blockchain_id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    retired_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT retired_payout_references_pkey PRIMARY KEY (external_id)
);

GRANT SELECT ON public.retired_payout_references TO fiatless_runtime;

CREATE TABLE public.sweep_verdicts (
    deposit_wallet_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    verdict text NOT NULL,
    decided_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT sweep_verdicts_pkey PRIMARY KEY (deposit_wallet_id, chain_asset_id),
    CONSTRAINT ck_sweep_verdicts_verdict CHECK (
        verdict IN (
            'zero_balance', 'below_threshold', 'token_refused', 'treasury_refuses',
            'fee_payer_short', 'fee_above_cap'
        )
    ),
    CONSTRAINT fk_sweep_verdicts_chain_asset FOREIGN KEY (chain_asset_id)
        REFERENCES public.chain_assets (id) ON DELETE RESTRICT,
    CONSTRAINT fk_sweep_verdicts_deposit_wallet FOREIGN KEY (deposit_wallet_id)
        REFERENCES public.deposit_wallets (id) ON DELETE RESTRICT
);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.sweep_verdicts TO fiatless_runtime;

CREATE TABLE public.task_health (
    task_name text NOT NULL,
    state text NOT NULL,
    cycle_delay_seconds integer NOT NULL,
    timeout_seconds integer NOT NULL,
    runner_id text NOT NULL,
    last_started_at timestamptz NOT NULL,
    last_success_at timestamptz,
    last_failure_at timestamptz,
    last_error text,
    consecutive_failures integer NOT NULL DEFAULT 0,
    run_count bigint NOT NULL DEFAULT 1,
    success_count bigint NOT NULL DEFAULT 0,
    failure_count bigint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    CONSTRAINT task_health_pkey PRIMARY KEY (task_name),
    CONSTRAINT ck_task_health_clock CHECK (
        updated_at >= created_at
        AND last_started_at >= created_at
        AND (last_success_at IS NULL OR last_success_at >= created_at)
        AND (last_failure_at IS NULL OR last_failure_at >= created_at)
    ),
    CONSTRAINT ck_task_health_consecutive CHECK (consecutive_failures <= failure_count),
    CONSTRAINT ck_task_health_consecutive_failures_not_negative CHECK (consecutive_failures >= 0),
    CONSTRAINT ck_task_health_counts CHECK ((success_count + failure_count) <= run_count),
    CONSTRAINT ck_task_health_cycle_delay_seconds_positive CHECK (cycle_delay_seconds > 0),
    CONSTRAINT ck_task_health_failure_count_not_negative CHECK (failure_count >= 0),
    CONSTRAINT ck_task_health_failure_evidence CHECK (
        (last_failure_at IS NULL AND last_error IS NULL)
        OR (last_failure_at IS NOT NULL AND last_error IS NOT NULL AND btrim(last_error) <> '')
    ),
    CONSTRAINT ck_task_health_run_count_positive CHECK (run_count > 0),
    CONSTRAINT ck_task_health_runner_id_not_blank CHECK (btrim(runner_id) <> ''),
    CONSTRAINT ck_task_health_state CHECK (state IN ('running', 'succeeded', 'failed')),
    CONSTRAINT ck_task_health_state_evidence CHECK (
        (state <> 'succeeded' OR last_success_at IS NOT NULL)
        AND (state <> 'failed' OR last_failure_at IS NOT NULL)
    ),
    CONSTRAINT ck_task_health_success_count_not_negative CHECK (success_count >= 0),
    CONSTRAINT ck_task_health_task_name_not_blank CHECK (btrim(task_name) <> ''),
    CONSTRAINT ck_task_health_timeout_seconds_positive CHECK (timeout_seconds > 0)
);
COMMENT ON TABLE public.task_health IS
    'Last start/success/failure and stuck-run evidence per RECURRING task name, shared by every '
    'replica; read by /readyz and the scrape. One-shot per-wallet jobs are tracked in '
    'history_backfill_jobs instead.';
COMMENT ON COLUMN public.task_health.runner_id IS
    'Identity of the process that wrote this row last. Attribution only; the key is the task '
    'name.';
COMMENT ON COLUMN public.task_health.consecutive_failures IS
    'Reset to zero by a success. A lane failing repeatedly is a provider or node problem, not a '
    'backlog.';

CREATE INDEX idx_task_health_stale ON public.task_health (updated_at);

GRANT SELECT, INSERT, UPDATE ON public.task_health TO fiatless_runtime;
GRANT SELECT ON public.task_health TO fiatless_admin;

CREATE TABLE public.transaction_usd_rates (
    chain_transaction_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    usd_rate numeric NOT NULL,
    CONSTRAINT transaction_usd_rates_pkey PRIMARY KEY (chain_transaction_id, chain_asset_id),
    CONSTRAINT transaction_usd_rates_positive CHECK (usd_rate > (0)::numeric)
);

GRANT SELECT, INSERT, DELETE ON public.transaction_usd_rates TO fiatless_runtime;

CREATE TABLE public.treasury_counts (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    "position" bigint NOT NULL,
    block_hash text,
    custody_balance numeric NOT NULL,
    counted numeric NOT NULL,
    gap numeric NOT NULL,
    posting_id uuid,
    audit_event_id uuid,
    console_audit_event_id uuid NOT NULL,
    reason text NOT NULL,
    created_by text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT treasury_counts_pkey PRIMARY KEY (id),
    CONSTRAINT uq_treasury_counts_audit_event UNIQUE (audit_event_id),
    CONSTRAINT uq_treasury_counts_console_audit_event UNIQUE (console_audit_event_id),
    CONSTRAINT uq_treasury_counts_position UNIQUE (blockchain_id, chain_asset_id, "position"),
    CONSTRAINT uq_treasury_counts_posting UNIQUE (posting_id),
    CONSTRAINT ck_treasury_counts_amounts CHECK (
        custody_balance >= (0)::numeric
        AND (custody_balance)::text NOT IN ('NaN', 'Infinity')
        AND (counted)::text NOT IN ('NaN', 'Infinity', '-Infinity')
        AND gap = (custody_balance - counted)
        AND (
            gap > (0)::numeric
            OR (gap = (0)::numeric AND posting_id IS NULL AND audit_event_id IS NULL)
        )
    ),
    CONSTRAINT ck_treasury_counts_block_hash CHECK (block_hash IS NULL OR btrim(block_hash) <> ''),
    CONSTRAINT ck_treasury_counts_created_by CHECK (btrim(created_by) <> ''),
    CONSTRAINT ck_treasury_counts_position CHECK ("position" >= 0),
    CONSTRAINT ck_treasury_counts_reason CHECK (btrim(reason) <> ''),
    CONSTRAINT fk_treasury_counts_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT fk_treasury_counts_audit_event FOREIGN KEY (audit_event_id)
        REFERENCES public.audit_events (id),
    CONSTRAINT fk_treasury_counts_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id),
    CONSTRAINT fk_treasury_counts_console_audit_event FOREIGN KEY (console_audit_event_id)
        REFERENCES public.audit_events (id),
    CONSTRAINT fk_treasury_counts_posting FOREIGN KEY (posting_id)
        REFERENCES public.ledger_postings (id)
);

GRANT SELECT, INSERT ON public.treasury_counts TO fiatless_runtime;
GRANT SELECT ON public.treasury_counts TO fiatless_admin;

CREATE TABLE public.treasury_custody (
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    "position" bigint NOT NULL,
    block_hash text,
    source text NOT NULL,
    treasury_balance numeric NOT NULL,
    read_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    evaluated_at timestamptz,
    unsettled_reason text,
    treasury_counted numeric,
    staked_balance numeric,
    CONSTRAINT treasury_custody_pkey PRIMARY KEY (blockchain_id, chain_asset_id),
    CONSTRAINT ck_treasury_custody_balance CHECK (treasury_balance >= (0)::numeric AND (treasury_balance)::text NOT IN ('NaN', 'Infinity')),
    CONSTRAINT ck_treasury_custody_block_hash CHECK (block_hash IS NULL OR btrim(block_hash) <> ''),
    CONSTRAINT ck_treasury_custody_evaluation CHECK (
        (evaluated_at IS NULL AND unsettled_reason IS NULL AND treasury_counted IS NULL)
        OR (
            evaluated_at IS NOT NULL
            AND unsettled_reason IS NOT NULL
            AND btrim(unsettled_reason) <> ''
            AND treasury_counted IS NULL
        )
        OR (
            evaluated_at IS NOT NULL
            AND unsettled_reason IS NULL
            AND treasury_counted IS NOT NULL
            AND (treasury_counted)::text NOT IN ('NaN', 'Infinity', '-Infinity')
        )
    ),
    CONSTRAINT ck_treasury_custody_position CHECK ("position" >= 0),
    CONSTRAINT ck_treasury_custody_source CHECK (source IN ('node', 'recorded')),
    CONSTRAINT ck_treasury_custody_staked CHECK (
        staked_balance IS NULL
        OR (staked_balance >= (0)::numeric AND (staked_balance)::text NOT IN ('NaN', 'Infinity'))
    ),
    CONSTRAINT fk_treasury_custody_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT fk_treasury_custody_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id)
);

GRANT SELECT, INSERT, UPDATE ON public.treasury_custody TO fiatless_runtime;
GRANT SELECT ON public.treasury_custody TO fiatless_admin;

CREATE TABLE public.treasury_freshness (
    blockchain_id uuid NOT NULL,
    main_address text NOT NULL,
    floor_position bigint NOT NULL,
    used_before boolean,
    finding text,
    checked_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT treasury_freshness_pkey PRIMARY KEY (blockchain_id),
    CONSTRAINT ck_treasury_freshness_floor CHECK (floor_position >= 0),
    CONSTRAINT ck_treasury_freshness_verdict CHECK (
        (used_before IS NULL AND finding IS NULL AND checked_at IS NULL)
        OR (used_before IS FALSE AND finding IS NULL AND checked_at IS NOT NULL)
        OR (used_before IS TRUE AND COALESCE(btrim(finding), '') <> '' AND checked_at IS NOT NULL)
    ),
    CONSTRAINT fk_treasury_freshness_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id)
);

GRANT SELECT, INSERT, UPDATE ON public.treasury_freshness TO fiatless_runtime;

CREATE TABLE public.treasury_funding_gates (
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    opened_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    opened_position bigint NOT NULL,
    CONSTRAINT treasury_funding_gates_pkey PRIMARY KEY (blockchain_id, chain_asset_id),
    CONSTRAINT fk_treasury_funding_gates_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT fk_treasury_funding_gates_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id)
);

GRANT SELECT, INSERT ON public.treasury_funding_gates TO fiatless_runtime;
GRANT SELECT ON public.treasury_funding_gates TO fiatless_admin;

CREATE TABLE public.treasury_funding_refusals (
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    refused_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT treasury_funding_refusals_pkey PRIMARY KEY (blockchain_id, chain_asset_id),
    CONSTRAINT fk_treasury_funding_refusals_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT fk_treasury_funding_refusals_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id)
);

GRANT SELECT, INSERT, UPDATE ON public.treasury_funding_refusals TO fiatless_runtime;

CREATE TABLE public.treasury_incidents (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    blockchain_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    wallet_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    amount numeric NOT NULL,
    kind text NOT NULL,
    detected_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    acknowledged_at timestamptz,
    acknowledged_by text,
    acknowledgement_reason text,
    paid_no_payout boolean NOT NULL DEFAULT false,
    CONSTRAINT treasury_incidents_pkey PRIMARY KEY (id),
    CONSTRAINT uq_treasury_incidents_transaction_asset_kind UNIQUE (chain_transaction_id, chain_asset_id, kind),
    CONSTRAINT ck_treasury_incidents_acknowledged_by CHECK (acknowledged_by IS NULL OR btrim(acknowledged_by) <> ''),
    CONSTRAINT ck_treasury_incidents_acknowledgement CHECK (
        (acknowledged_at IS NULL) = (acknowledged_by IS NULL)
        AND (acknowledged_at IS NULL) = (acknowledgement_reason IS NULL)
    ),
    CONSTRAINT ck_treasury_incidents_acknowledgement_reason CHECK (acknowledgement_reason IS NULL OR btrim(acknowledgement_reason) <> ''),
    CONSTRAINT ck_treasury_incidents_kind CHECK (
        kind IN (
            'outside_outflow', 'reserved_input_spent', 'fee_hold_overrun', 'transfer_shortfall',
            'failed_payout_landed', 'rent_hold_overrun'
        )
    ),
    CONSTRAINT ck_treasury_incidents_paid_no_payout CHECK (
        NOT paid_no_payout
        OR (acknowledged_at IS NOT NULL AND kind IN ('outside_outflow', 'reserved_input_spent'))
    ),
    CONSTRAINT fk_treasury_incidents_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT fk_treasury_incidents_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id),
    CONSTRAINT fk_treasury_incidents_transaction FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES public.chain_transactions (id, blockchain_id),
    CONSTRAINT fk_treasury_incidents_wallet FOREIGN KEY (wallet_id) REFERENCES public.wallets (id)
);
COMMENT ON COLUMN public.treasury_incidents.paid_no_payout IS
    'The acknowledging operator answered that this outflow paid no payout, so it holds no payout '
    'it pays exactly.';

GRANT SELECT, INSERT ON public.treasury_incidents TO fiatless_runtime;
GRANT SELECT ON public.treasury_incidents TO fiatless_admin;
GRANT UPDATE (acknowledged_at, acknowledged_by, acknowledgement_reason, paid_no_payout) ON public.treasury_incidents TO fiatless_admin;

CREATE TABLE public.treasury_posted_balances (
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    posted numeric NOT NULL,
    CONSTRAINT treasury_posted_balances_pkey PRIMARY KEY (blockchain_id, chain_asset_id)
);

GRANT SELECT, INSERT, UPDATE ON public.treasury_posted_balances TO fiatless_runtime;

CREATE TABLE public.treasury_transfer_refusals (
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    refused_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT treasury_transfer_refusals_pkey PRIMARY KEY (blockchain_id, chain_asset_id),
    CONSTRAINT fk_treasury_transfer_refusals_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT fk_treasury_transfer_refusals_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id)
);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.treasury_transfer_refusals TO fiatless_runtime;

CREATE TABLE public.unlinked_sweep_landings (
    chain_transaction_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    CONSTRAINT unlinked_sweep_landings_pkey PRIMARY KEY (chain_transaction_id)
);

CREATE INDEX idx_unlinked_sweep_landings_network ON public.unlinked_sweep_landings (blockchain_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.unlinked_sweep_landings TO fiatless_runtime;

CREATE TABLE public.unrequested_arrival_incidents (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    blockchain_id uuid NOT NULL,
    deposit_wallet_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    amount numeric NOT NULL,
    status text NOT NULL DEFAULT 'open',
    detected_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_seen_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    closed_at timestamptz,
    decided_by text,
    decision_reason text,
    audit_event_id uuid,
    CONSTRAINT unrequested_arrival_incidents_pkey PRIMARY KEY (id),
    CONSTRAINT ck_unrequested_arrival_incidents_amount CHECK (amount > (0)::numeric AND amount <> 'Infinity'::numeric AND (amount)::text <> 'NaN'),
    CONSTRAINT ck_unrequested_arrival_incidents_closed CHECK (
        (status = 'open') = (closed_at IS NULL)
        AND (closed_at IS NULL OR closed_at >= detected_at)
        AND last_seen_at >= detected_at
    ),
    CONSTRAINT ck_unrequested_arrival_incidents_decision CHECK (
        (status IN ('accepted', 'dismissed')) = (audit_event_id IS NOT NULL)
        AND (audit_event_id IS NULL) = (decided_by IS NULL)
        AND (audit_event_id IS NULL) = (decision_reason IS NULL)
        AND (decided_by IS NULL OR btrim(decided_by) <> '')
        AND (decision_reason IS NULL OR btrim(decision_reason) <> '')
    ),
    CONSTRAINT ck_unrequested_arrival_incidents_status CHECK (status IN ('open', 'accepted', 'dismissed', 'resolved')),
    CONSTRAINT fk_unrequested_arrival_incidents_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT fk_unrequested_arrival_incidents_audit FOREIGN KEY (audit_event_id)
        REFERENCES public.audit_events (id),
    CONSTRAINT fk_unrequested_arrival_incidents_wallet FOREIGN KEY (deposit_wallet_id, blockchain_id)
        REFERENCES public.deposit_wallets (id, blockchain_id)
);

CREATE INDEX idx_unrequested_arrival_incidents_decided ON public.unrequested_arrival_incidents (deposit_wallet_id, chain_asset_id)
    WHERE status IN ('accepted', 'dismissed');
CREATE UNIQUE INDEX uq_unrequested_arrival_incidents_open ON public.unrequested_arrival_incidents (deposit_wallet_id, chain_asset_id)
    WHERE status = 'open';

GRANT SELECT, INSERT, UPDATE ON public.unrequested_arrival_incidents TO fiatless_runtime;
GRANT SELECT ON public.unrequested_arrival_incidents TO fiatless_admin;

CREATE TABLE public.unrequested_arrival_dismissals (
    chain_effect_id uuid NOT NULL,
    incident_id uuid NOT NULL,
    CONSTRAINT unrequested_arrival_dismissals_pkey PRIMARY KEY (chain_effect_id),
    CONSTRAINT fk_unrequested_arrival_dismissals_effect FOREIGN KEY (chain_effect_id)
        REFERENCES public.chain_effects (id),
    CONSTRAINT fk_unrequested_arrival_dismissals_incident FOREIGN KEY (incident_id)
        REFERENCES public.unrequested_arrival_incidents (id)
);

CREATE INDEX idx_unrequested_arrival_dismissals_incident ON public.unrequested_arrival_dismissals (incident_id);

GRANT SELECT, INSERT ON public.unrequested_arrival_dismissals TO fiatless_runtime;

CREATE TABLE public.unrequested_arrival_payments (
    incident_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    amount numeric NOT NULL,
    CONSTRAINT unrequested_arrival_payments_pkey PRIMARY KEY (incident_id, chain_transaction_id),
    CONSTRAINT ck_unrequested_arrival_payments_amount CHECK (amount > (0)::numeric AND amount <> 'Infinity'::numeric AND (amount)::text <> 'NaN'),
    CONSTRAINT fk_unrequested_arrival_payments_incident FOREIGN KEY (incident_id)
        REFERENCES public.unrequested_arrival_incidents (id)
);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.unrequested_arrival_payments TO fiatless_runtime;
GRANT SELECT ON public.unrequested_arrival_payments TO fiatless_admin;

CREATE TABLE public.unsettled_payout_landings (
    signed_transaction_intent_id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    CONSTRAINT unsettled_payout_landings_pkey PRIMARY KEY (signed_transaction_intent_id)
);

CREATE INDEX idx_unsettled_payout_landings_network ON public.unsettled_payout_landings (blockchain_id);
CREATE INDEX idx_unsettled_payout_landings_transaction ON public.unsettled_payout_landings (chain_transaction_id);
CREATE INDEX idx_unsettled_payout_landings_withdrawal ON public.unsettled_payout_landings (withdrawal_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.unsettled_payout_landings TO fiatless_runtime;

CREATE TABLE public.unswept_deposit_credits (
    chain_effect_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    deposit_wallet_id uuid NOT NULL,
    confirmed_at timestamptz NOT NULL,
    credited_at timestamptz NOT NULL,
    CONSTRAINT unswept_deposit_credits_pkey PRIMARY KEY (chain_effect_id)
);

CREATE INDEX idx_unswept_deposit_credits_oldest ON public.unswept_deposit_credits (chain_asset_id, confirmed_at) INCLUDE (credited_at);
CREATE INDEX idx_unswept_deposit_credits_wallet ON public.unswept_deposit_credits (deposit_wallet_id, chain_asset_id, confirmed_at);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.unswept_deposit_credits TO fiatless_runtime;

CREATE TABLE public.wallet_movements (
    wallet_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    amount numeric NOT NULL,
    event_time timestamptz,
    block_position bigint,
    CONSTRAINT wallet_movements_pkey PRIMARY KEY (wallet_id, chain_asset_id, chain_transaction_id)
);

CREATE INDEX idx_wallet_movements_network_time ON public.wallet_movements (blockchain_id, event_time);
CREATE INDEX idx_wallet_movements_transaction ON public.wallet_movements (chain_transaction_id, event_time);
CREATE INDEX idx_wallet_movements_wallet_time ON public.wallet_movements (wallet_id, event_time);
CREATE UNIQUE INDEX uq_wallet_movements_console_id ON public.wallet_movements (((((((wallet_id)::text || ':'::text) || (chain_asset_id)::text) || ':'::text) || (chain_transaction_id)::text)));

GRANT SELECT, INSERT, UPDATE, DELETE ON public.wallet_movements TO fiatless_runtime;

CREATE TABLE public.webhook_endpoints (
    id uuid NOT NULL,
    url text NOT NULL,
    description text,
    secret_version integer NOT NULL DEFAULT 1,
    status text NOT NULL DEFAULT 'active',
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    events text[],
    CONSTRAINT webhook_endpoints_pkey PRIMARY KEY (id),
    CONSTRAINT ck_webhook_endpoints_description_length CHECK (char_length(description) <= 255),
    CONSTRAINT ck_webhook_endpoints_description_not_blank CHECK (description IS NULL OR btrim(description) <> ''),
    CONSTRAINT ck_webhook_endpoints_events CHECK (events IS NULL OR (cardinality(events) > 0 AND array_position(events, NULL::text) IS NULL)),
    CONSTRAINT ck_webhook_endpoints_secret_version_positive CHECK (secret_version > 0),
    CONSTRAINT ck_webhook_endpoints_status CHECK (status IN ('active', 'disabled')),
    CONSTRAINT ck_webhook_endpoints_updated CHECK (updated_at >= created_at),
    CONSTRAINT ck_webhook_endpoints_url_format CHECK (url ~ '^https?://[^[:space:]]+$' AND length(url) >= 9 AND length(url) <= 2048)
);
COMMENT ON COLUMN public.webhook_endpoints.events IS
    'The event types the endpoint receives; NULL for every type, a later one included.';

CREATE INDEX idx_webhook_endpoints_active ON public.webhook_endpoints (id) WHERE status = 'active';
CREATE UNIQUE INDEX uq_webhook_endpoints_active_url ON public.webhook_endpoints (url)
    WHERE status = 'active';

GRANT SELECT, INSERT, UPDATE ON public.webhook_endpoints TO fiatless_runtime;

CREATE TABLE public.webhook_deliveries (
    id uuid NOT NULL,
    outbox_event_id uuid NOT NULL,
    webhook_endpoint_id uuid NOT NULL,
    status text NOT NULL DEFAULT 'pending',
    attempt_count integer NOT NULL DEFAULT 0,
    max_attempts integer NOT NULL DEFAULT 12,
    next_attempt_at timestamptz,
    lease_expires_at timestamptz,
    lease_fencing_token bigint NOT NULL DEFAULT 0,
    last_attempt_at timestamptz,
    last_status_code integer,
    last_error_code text,
    terminal_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    replay_generation integer NOT NULL DEFAULT 0,
    replayed_from_delivery_id uuid,
    replay_requested_by text,
    CONSTRAINT webhook_deliveries_pkey PRIMARY KEY (id),
    CONSTRAINT uq_webhook_deliveries_event_endpoint_generation UNIQUE (outbox_event_id, webhook_endpoint_id, replay_generation),
    CONSTRAINT ck_webhook_deliveries_attempt_count_not_negative CHECK (attempt_count >= 0),
    CONSTRAINT ck_webhook_deliveries_attempts CHECK (attempt_count <= max_attempts),
    CONSTRAINT ck_webhook_deliveries_last_error_code_format CHECK (last_error_code IS NULL OR last_error_code ~ '^[a-z][a-z0-9_]{0,99}$'),
    CONSTRAINT ck_webhook_deliveries_last_status_code_range CHECK (last_status_code IS NULL OR last_status_code BETWEEN 100 AND 599),
    CONSTRAINT ck_webhook_deliveries_lease CHECK (
        (
            status = 'delivering'
            AND lease_expires_at IS NOT NULL
            AND last_attempt_at IS NOT NULL
            AND lease_expires_at > last_attempt_at
            AND lease_fencing_token > 0
            AND attempt_count > 0
        )
        OR (status <> 'delivering' AND lease_expires_at IS NULL)
    ),
    CONSTRAINT ck_webhook_deliveries_lease_fencing_token_not_negative CHECK (lease_fencing_token >= 0),
    CONSTRAINT ck_webhook_deliveries_max_attempts_positive CHECK (max_attempts > 0),
    CONSTRAINT ck_webhook_deliveries_queue CHECK (
        (status = 'pending' AND next_attempt_at IS NOT NULL)
        OR (status <> 'pending' AND (status = 'delivering' OR next_attempt_at IS NULL))
    ),
    CONSTRAINT ck_webhook_deliveries_replay CHECK (
        (
            replay_generation = 0
            AND replayed_from_delivery_id IS NULL
            AND replay_requested_by IS NULL
        )
        OR (
            replay_generation > 0
            AND replayed_from_delivery_id IS NOT NULL
            AND replay_requested_by IS NOT NULL
            AND btrim(replay_requested_by) <> ''
        )
    ),
    CONSTRAINT ck_webhook_deliveries_replay_generation_not_negative CHECK (replay_generation >= 0),
    CONSTRAINT ck_webhook_deliveries_result CHECK (
        (status = 'delivered' AND terminal_at IS NOT NULL AND last_status_code IS NOT NULL)
        OR (status IN ('failed', 'superseded') AND terminal_at IS NOT NULL)
        OR (status IN ('pending', 'delivering') AND terminal_at IS NULL)
    ),
    CONSTRAINT ck_webhook_deliveries_status CHECK (status IN ('pending', 'delivering', 'delivered', 'failed', 'superseded')),
    CONSTRAINT ck_webhook_deliveries_updated CHECK (updated_at >= created_at),
    CONSTRAINT fk_webhook_deliveries_endpoint FOREIGN KEY (webhook_endpoint_id)
        REFERENCES public.webhook_endpoints (id) ON DELETE RESTRICT,
    CONSTRAINT fk_webhook_deliveries_outbox_event FOREIGN KEY (outbox_event_id)
        REFERENCES public.outbox_events (id) ON DELETE RESTRICT
);
COMMENT ON COLUMN public.webhook_deliveries.replay_generation IS
    'Zero for the fan-out delivery; N for the Nth manual replay of the same event to the same '
    'endpoint.';
COMMENT ON COLUMN public.webhook_deliveries.replayed_from_delivery_id IS
    'The delivery this replay was requested from. Its own row is never modified.';

CREATE INDEX idx_webhook_deliveries_ended ON public.webhook_deliveries (terminal_at)
    WHERE terminal_at IS NOT NULL;
CREATE INDEX idx_webhook_deliveries_endpoint_ready ON public.webhook_deliveries (webhook_endpoint_id, next_attempt_at, created_at, id)
    WHERE status = 'pending';
CREATE INDEX idx_webhook_deliveries_expired_lease ON public.webhook_deliveries (lease_expires_at, id)
    WHERE status = 'delivering';
CREATE INDEX idx_webhook_deliveries_page ON public.webhook_deliveries (created_at DESC, id DESC);
CREATE INDEX idx_webhook_deliveries_replayed_from ON public.webhook_deliveries (replayed_from_delivery_id)
    WHERE replayed_from_delivery_id IS NOT NULL;

ALTER TABLE public.webhook_deliveries ADD CONSTRAINT fk_webhook_deliveries_replayed_from_delivery FOREIGN KEY (replayed_from_delivery_id)
    REFERENCES public.webhook_deliveries (id) ON DELETE RESTRICT;

GRANT SELECT, INSERT, UPDATE, DELETE ON public.webhook_deliveries TO fiatless_runtime;

CREATE TABLE public.webhook_delivery_totals (
    status text NOT NULL,
    slot smallint NOT NULL,
    total bigint NOT NULL,
    CONSTRAINT webhook_delivery_totals_pkey PRIMARY KEY (status, slot),
    CONSTRAINT ck_webhook_delivery_totals_slot CHECK (slot >= 0 AND slot < 16),
    CONSTRAINT ck_webhook_delivery_totals_status CHECK (status IN ('failed', 'superseded')),
    CONSTRAINT ck_webhook_delivery_totals_total CHECK (total >= 0)
);

GRANT SELECT, INSERT, UPDATE ON public.webhook_delivery_totals TO fiatless_runtime;

CREATE TABLE public.webhook_private_addresses (
    singleton boolean NOT NULL DEFAULT true,
    block_private_addresses boolean NOT NULL,
    allowlist cidr[] NOT NULL,
    CONSTRAINT webhook_private_addresses_pkey PRIMARY KEY (singleton),
    CONSTRAINT ck_webhook_private_addresses_singleton CHECK (singleton)
);

GRANT SELECT, INSERT, UPDATE ON public.webhook_private_addresses TO fiatless_runtime;

CREATE TABLE public.withdrawal_refund_codes (
    code text NOT NULL,
    proof text NOT NULL,
    CONSTRAINT withdrawal_refund_codes_pkey PRIMARY KEY (code),
    CONSTRAINT ck_withdrawal_refund_codes_code CHECK (code ~ '^[a-z][a-z0-9_]{0,63}$'),
    CONSTRAINT ck_withdrawal_refund_codes_proof CHECK (proof IN ('nothing_signed', 'resend_unanswered', 'send_refused'))
);
COMMENT ON TABLE public.withdrawal_refund_codes IS
    'The withdrawals.last_error codes for which a signing claim handed back to the queue gets its attempt back, '
    'and what proves its claim sent nothing: no intent signed at its fence, its own re-send unanswered with none '
    'signed, or its own Bitcoin send refused by the node. protect_withdrawal_lease_fence reads it.';

GRANT SELECT ON public.withdrawal_refund_codes TO fiatless_runtime;

CREATE TABLE public.withdrawal_reservations (
    id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    ledger_account_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    purpose text NOT NULL,
    generation bigint NOT NULL DEFAULT 1,
    amount numeric NOT NULL,
    status text NOT NULL DEFAULT 'active',
    withdrawal_fencing_token bigint NOT NULL,
    reservation_token uuid NOT NULL,
    reserved_by text NOT NULL,
    settlement_posting_id uuid,
    release_reason_code text,
    released_by text,
    terminal_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT withdrawal_reservations_pkey PRIMARY KEY (id),
    CONSTRAINT uq_withdrawal_reservations_generation UNIQUE (withdrawal_id, purpose, generation),
    CONSTRAINT withdrawal_reservations_reservation_token_key UNIQUE (reservation_token),
    CONSTRAINT withdrawal_reservations_settlement_posting_id_key UNIQUE (settlement_posting_id),
    CONSTRAINT ck_withdrawal_reservations_amount_positive CHECK (amount > (0)::numeric AND (amount)::text NOT IN ('NaN', 'Infinity', '-Infinity')),
    CONSTRAINT ck_withdrawal_reservations_generation_positive CHECK (generation > 0),
    CONSTRAINT ck_withdrawal_reservations_purpose CHECK (purpose IN ('principal', 'network_fee', 'account_rent')),
    CONSTRAINT ck_withdrawal_reservations_reserved_by_not_blank CHECK (btrim(reserved_by) <> ''),
    CONSTRAINT ck_withdrawal_reservations_result CHECK (
        (
            status = 'active'
            AND settlement_posting_id IS NULL
            AND release_reason_code IS NULL
            AND released_by IS NULL
            AND terminal_at IS NULL
        )
        OR (
            status = 'consumed'
            AND settlement_posting_id IS NOT NULL
            AND (
                release_reason_code IS NULL
                OR (purpose = 'account_rent' AND release_reason_code = 'rent_partially_charged')
            )
            AND released_by IS NULL
            AND terminal_at IS NOT NULL
        )
        OR (
            status = 'released'
            AND settlement_posting_id IS NULL
            AND release_reason_code IS NOT NULL
            AND btrim(release_reason_code) <> ''
            AND released_by IS NOT NULL
            AND btrim(released_by) <> ''
            AND terminal_at IS NOT NULL
        )
    ),
    CONSTRAINT ck_withdrawal_reservations_status CHECK (status IN ('active', 'consumed', 'released')),
    CONSTRAINT ck_withdrawal_reservations_terminal_not_before_created CHECK (terminal_at IS NULL OR terminal_at >= created_at),
    CONSTRAINT ck_withdrawal_reservations_updated_not_before_created CHECK (updated_at >= created_at),
    CONSTRAINT ck_withdrawal_reservations_withdrawal_token_positive CHECK (withdrawal_fencing_token > 0),
    CONSTRAINT fk_withdrawal_reservations_account FOREIGN KEY (ledger_account_id, blockchain_id, chain_asset_id)
        REFERENCES public.ledger_accounts (id, blockchain_id, chain_asset_id) ON DELETE RESTRICT,
    CONSTRAINT fk_withdrawal_reservations_settlement_posting FOREIGN KEY (settlement_posting_id)
        REFERENCES public.ledger_postings (id) ON DELETE RESTRICT,
    CONSTRAINT fk_withdrawal_reservations_withdrawal FOREIGN KEY (withdrawal_id, blockchain_id)
        REFERENCES public.withdrawals (id, blockchain_id) ON DELETE RESTRICT
);
COMMENT ON TABLE public.withdrawal_reservations IS
    'Durable exact balance holds shared by every withdrawal/sweep-capable replica.';

CREATE INDEX idx_withdrawal_reservations_account_active ON public.withdrawal_reservations (ledger_account_id, created_at, id)
    WHERE status = 'active';
CREATE UNIQUE INDEX uq_withdrawal_reservations_active ON public.withdrawal_reservations (withdrawal_id, purpose)
    WHERE status = 'active';

GRANT SELECT, INSERT, UPDATE, DELETE ON public.withdrawal_reservations TO fiatless_runtime;

CREATE TABLE public.withdrawal_settlement_rulings (
    withdrawal_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    outcome text NOT NULL,
    audit_event_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT withdrawal_settlement_rulings_pkey PRIMARY KEY (withdrawal_id, chain_transaction_id),
    CONSTRAINT ck_withdrawal_settlement_rulings_outcome CHECK (outcome IN ('delivered', 'failed')),
    CONSTRAINT fk_withdrawal_settlement_rulings_audit_event FOREIGN KEY (audit_event_id)
        REFERENCES public.audit_events (id),
    CONSTRAINT fk_withdrawal_settlement_rulings_transaction FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES public.chain_transactions (id, blockchain_id),
    CONSTRAINT fk_withdrawal_settlement_rulings_withdrawal FOREIGN KEY (withdrawal_id)
        REFERENCES public.withdrawals (id)
);

GRANT SELECT, INSERT ON public.withdrawal_settlement_rulings TO fiatless_runtime;

CREATE TABLE public.xrpl_account_reserves (
    blockchain_id uuid NOT NULL,
    account_address text NOT NULL,
    xrp_balance_drops bigint NOT NULL,
    owner_count integer NOT NULL,
    reserve_base_drops bigint NOT NULL,
    reserve_increment_drops bigint NOT NULL,
    observed_ledger bigint NOT NULL,
    observed_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT pk_xrpl_account_reserves PRIMARY KEY (blockchain_id, account_address),
    CONSTRAINT ck_xrpl_account_reserves_account_address_format CHECK (account_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'),
    CONSTRAINT ck_xrpl_account_reserves_observed_ledger_range CHECK (observed_ledger > 0 AND observed_ledger <= 4294967295),
    CONSTRAINT ck_xrpl_account_reserves_owner_count_not_negative CHECK (owner_count >= 0),
    CONSTRAINT ck_xrpl_account_reserves_reserve_base_drops_positive CHECK (reserve_base_drops > 0),
    CONSTRAINT ck_xrpl_account_reserves_reserve_increment_drops_positive CHECK (reserve_increment_drops > 0),
    CONSTRAINT ck_xrpl_account_reserves_xrp_balance_drops_range CHECK (xrp_balance_drops BETWEEN 0 AND 100000000000000000),
    CONSTRAINT fk_xrpl_account_reserves_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT
);
COMMENT ON TABLE public.xrpl_account_reserves IS
    'Last observed XRP balance, owner count and network reserve parameters per XRPL account.';

GRANT SELECT, INSERT, UPDATE ON public.xrpl_account_reserves TO fiatless_runtime;
GRANT SELECT ON public.xrpl_account_reserves TO fiatless_admin;

CREATE TABLE public.xrpl_supported_issuers (
    blockchain_id uuid NOT NULL,
    issuer_address text NOT NULL,
    requires_authorization boolean NOT NULL,
    approved_by text NOT NULL,
    reason text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT pk_xrpl_supported_issuers PRIMARY KEY (blockchain_id, issuer_address),
    CONSTRAINT ck_xrpl_supported_issuers_approved_by_length CHECK (btrim(approved_by) <> '' AND length(approved_by) <= 255),
    CONSTRAINT ck_xrpl_supported_issuers_issuer_address_format CHECK (issuer_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'),
    CONSTRAINT ck_xrpl_supported_issuers_reason_length CHECK (btrim(reason) <> '' AND length(reason) <= 1000),
    CONSTRAINT fk_xrpl_supported_issuers_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT
);
COMMENT ON TABLE public.xrpl_supported_issuers IS
    'Operator policy: the exact XRPL accounts whose issued currencies this deployment will hold.';

GRANT SELECT, INSERT ON public.xrpl_supported_issuers TO fiatless_runtime;

CREATE TABLE public.xrpl_trust_lines (
    blockchain_id uuid NOT NULL,
    account_address text NOT NULL,
    chain_asset_id uuid NOT NULL,
    trust_limit numeric NOT NULL,
    balance numeric NOT NULL,
    frozen boolean NOT NULL,
    peer_frozen boolean NOT NULL,
    authorized boolean NOT NULL,
    observed_ledger bigint NOT NULL,
    observed_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    issuer_global_freeze boolean NOT NULL DEFAULT false,
    issuer_transfer_rate bigint NOT NULL DEFAULT 0,
    CONSTRAINT pk_xrpl_trust_lines PRIMARY KEY (blockchain_id, account_address, chain_asset_id),
    CONSTRAINT ck_xrpl_trust_lines_account_address_format CHECK (account_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'),
    CONSTRAINT ck_xrpl_trust_lines_balance_finite CHECK ((balance)::text NOT IN ('NaN', 'Infinity', '-Infinity')),
    CONSTRAINT ck_xrpl_trust_lines_observed_ledger_range CHECK (observed_ledger > 0 AND observed_ledger <= 4294967295),
    CONSTRAINT ck_xrpl_trust_lines_trust_limit_not_negative CHECK (trust_limit >= (0)::numeric AND (trust_limit)::text NOT IN ('NaN', 'Infinity', '-Infinity')),
    CONSTRAINT fk_xrpl_trust_lines_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_xrpl_trust_lines_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT
);
COMMENT ON TABLE public.xrpl_trust_lines IS
    'Last observed XRPL trust line per (holder account, issued asset). A missing row means not '
    'provisioned, never "unknown, assume fine".';

CREATE INDEX idx_xrpl_trust_lines_asset ON public.xrpl_trust_lines (chain_asset_id, account_address);

GRANT SELECT, INSERT, UPDATE ON public.xrpl_trust_lines TO fiatless_runtime;

-- Keys to a table made after the one that holds them.
ALTER TABLE public.outbound_reconciliation_cases ADD CONSTRAINT fk_outbound_reconciliation_attempt FOREIGN KEY (broadcast_attempt_id, signed_transaction_intent_id)
    REFERENCES public.outbound_broadcast_attempts (id, signed_transaction_intent_id) ON DELETE RESTRICT;

ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner REVOKE ALL ON TYPES FROM PUBLIC;

ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner REVOKE ALL ON FUNCTIONS FROM PUBLIC;

INSERT INTO public.admin_roles (name, label, permissions) VALUES
    ('security_admin', 'Security Admin — full access', '["*"]'::jsonb);

INSERT INTO public.payout_approval_settings (
    mode, destination_24h_usd, install_hour_usd, install_day_usd, install_hour_payouts, install_day_payouts
) VALUES ('auto', 5000, 10000, 25000, 60, 500);

INSERT INTO public.withdrawal_refund_codes (code, proof) VALUES
    ('blockhash_unavailable', 'nothing_signed'),
    ('canonical_checkpoint_unavailable', 'nothing_signed'),
    ('destination_token_account_unknown', 'nothing_signed'),
    ('fee_below_node_floor', 'send_refused'),
    ('ledger_account_frozen', 'nothing_signed'),
    ('network_fee_above_limit', 'nothing_signed'),
    ('node_not_ready', 'send_refused'),
    ('reference_block_unavailable', 'nothing_signed'),
    ('rpc_estimate_failed', 'nothing_signed'),
    ('send_outcome_unknown', 'resend_unanswered'),
    ('signing_interrupted', 'nothing_signed'),
    ('treasury_funds_insufficient', 'nothing_signed'),
    ('trust_line_unavailable', 'nothing_signed'),
    ('validated_ledger_unchanged', 'nothing_signed');

COMMIT;
