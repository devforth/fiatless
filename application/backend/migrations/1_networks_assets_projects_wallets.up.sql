BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 1 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- v1 baseline version 1 — networks assets projects wallets.
--
-- Part of the compact baseline that replaced versions 1-112. The audited
-- pre-squash stream is tag legacy-migration-baseline-v0; this file is the
-- END STATE of the objects it owns, not a replay of how they got there.

--
-- Name: chain_runtime_identities; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.chain_runtime_identities (
    blockchain_id uuid NOT NULL,
    namespace character varying(8) NOT NULL,
    reference character varying(32) NOT NULL,
    activated_at timestamp(6) with time zone NOT NULL,
    created_by character varying(255) NOT NULL,
    change_reason text NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_chain_runtime_identities_audit CHECK (((btrim((created_by)::text) <> ''::text) AND (btrim(change_reason) <> ''::text) AND (activated_at >= created_at))),
    CONSTRAINT ck_chain_runtime_identities_namespace CHECK (((namespace)::text ~ '^[-a-z0-9]{3,8}$'::text)),
    CONSTRAINT ck_chain_runtime_identities_reference CHECK (((reference)::text ~ '^[-_a-zA-Z0-9]{1,32}$'::text))
);


ALTER TABLE public.chain_runtime_identities OWNER TO fiatless_schema_owner;

--
-- Name: chain_signer_bindings; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.chain_signer_bindings (
    blockchain_id uuid NOT NULL,
    signer_profile character varying(100) NOT NULL,
    derivation_scheme character varying(32) NOT NULL,
    coin_type bigint NOT NULL,
    main_address character varying(255) NOT NULL,
    main_derivation_path character varying(255) NOT NULL,
    activated_at timestamp(6) with time zone NOT NULL,
    created_by character varying(255) NOT NULL,
    change_reason text NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_chain_signer_bindings_coin_type CHECK (((coin_type >= 0) AND (coin_type < '2147483648'::bigint))),
    CONSTRAINT ck_chain_signer_bindings_profile CHECK (((signer_profile)::text ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT ck_chain_signer_bindings_scheme CHECK (((derivation_scheme)::text ~ '^[a-z][a-z0-9._-]{0,31}$'::text)),
    CONSTRAINT ck_chain_signer_bindings_values CHECK (((btrim((main_address)::text) <> ''::text) AND (btrim((main_derivation_path)::text) <> ''::text) AND (btrim((created_by)::text) <> ''::text) AND (btrim(change_reason) <> ''::text) AND (activated_at >= created_at)))
);


ALTER TABLE public.chain_signer_bindings OWNER TO fiatless_schema_owner;

--
-- Name: asset_allowlist_revisions; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.asset_allowlist_revisions (
    blockchain_id uuid NOT NULL,
    revision bigint NOT NULL,
    manifest jsonb NOT NULL,
    asset_count integer NOT NULL,
    content_hash character varying(128) NOT NULL,
    created_by character varying(255) NOT NULL,
    activated_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT asset_allowlist_revisions_check CHECK (((asset_count >= 0) AND (asset_count = jsonb_array_length(manifest)))),
    CONSTRAINT asset_allowlist_revisions_content_hash_check CHECK ((btrim((content_hash)::text) <> ''::text)),
    CONSTRAINT asset_allowlist_revisions_created_by_check CHECK ((btrim((created_by)::text) <> ''::text)),
    CONSTRAINT asset_allowlist_revisions_manifest_check CHECK ((jsonb_typeof(manifest) = 'array'::text)),
    CONSTRAINT asset_allowlist_revisions_revision_check CHECK ((revision > 0))
);


ALTER TABLE public.asset_allowlist_revisions OWNER TO fiatless_schema_owner;

--
-- Name: blockchains; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.blockchains (
    id uuid NOT NULL,
    chain_id uuid NOT NULL,
    name character varying(255) NOT NULL,
    symbol character varying(50) NOT NULL,
    network character varying(50),
    logo_url text,
    explorer_url text,
    meta jsonb,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);


ALTER TABLE public.blockchains OWNER TO fiatless_schema_owner;

--
-- Name: chain_asset_states; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.chain_asset_states (
    chain_asset_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    state character varying(32) NOT NULL,
    reason_code character varying(100),
    deposit_enabled boolean DEFAULT false NOT NULL,
    withdraw_enabled boolean DEFAULT false NOT NULL,
    sweep_enabled boolean DEFAULT false NOT NULL,
    allowlist_revision bigint NOT NULL,
    verified_position bigint,
    verified_block_hash text,
    verification jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT chain_asset_states_allowlist_revision_check CHECK ((allowlist_revision > 0)),
    CONSTRAINT chain_asset_states_check CHECK ((updated_at >= created_at)),
    CONSTRAINT chain_asset_states_state_check CHECK (((state)::text = ANY (ARRAY[('pending_validation'::character varying)::text, ('pending_backfill'::character varying)::text, ('active'::character varying)::text, ('quarantined'::character varying)::text, ('rejected'::character varying)::text]))),
    CONSTRAINT chain_asset_states_verification_check CHECK ((jsonb_typeof(verification) = 'object'::text)),
    CONSTRAINT chain_asset_states_verified_position_check CHECK ((verified_position >= 0)),
    CONSTRAINT ck_chain_asset_states_capabilities CHECK ((((state)::text = 'active'::text) OR ((NOT deposit_enabled) AND (NOT withdraw_enabled) AND (NOT sweep_enabled)))),
    CONSTRAINT ck_chain_asset_states_hash CHECK (((verified_block_hash IS NULL) OR (btrim(verified_block_hash) <> ''::text))),
    CONSTRAINT ck_chain_asset_states_reason CHECK (((((state)::text = 'active'::text) AND (reason_code IS NULL)) OR (((state)::text <> 'active'::text) AND (reason_code IS NOT NULL) AND (btrim((reason_code)::text) <> ''::text)))),
    CONSTRAINT ck_chain_asset_states_verification CHECK ((((state)::text <> 'active'::text) OR (verified_position IS NOT NULL)))
);


ALTER TABLE public.chain_asset_states OWNER TO fiatless_schema_owner;

--
-- Name: chain_assets; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.chain_assets (
    id uuid NOT NULL,
    legacy_token_id uuid,
    blockchain_id uuid NOT NULL,
    asset_key text NOT NULL,
    standard character varying(32) NOT NULL,
    amount_model character varying(32) NOT NULL,
    decimals integer,
    identity jsonb NOT NULL,
    registered_revision bigint NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    coin_id uuid NOT NULL,
    CONSTRAINT chain_assets_amount_model_check CHECK (((amount_model)::text = ANY (ARRAY[('atomic_integer'::character varying)::text, ('xrpl_decimal'::character varying)::text]))),
    CONSTRAINT chain_assets_asset_key_check CHECK ((btrim(asset_key) <> ''::text)),
    CONSTRAINT chain_assets_decimals_check CHECK (((decimals >= 0) AND (decimals <= 255))),
    CONSTRAINT chain_assets_identity_check CHECK ((jsonb_typeof(identity) = 'object'::text)),
    CONSTRAINT chain_assets_standard_check CHECK (((standard)::text = ANY (ARRAY[('native'::character varying)::text, ('evm_erc20'::character varying)::text, ('tron_trc10'::character varying)::text, ('tron_trc20'::character varying)::text, ('solana_spl'::character varying)::text, ('solana_token_2022'::character varying)::text, ('xrpl_issued'::character varying)::text, ('legacy_contract'::character varying)::text]))),
    CONSTRAINT ck_chain_assets_amount_model CHECK (((((amount_model)::text = 'atomic_integer'::text) AND (decimals IS NOT NULL)) OR (((amount_model)::text = 'xrpl_decimal'::text) AND (decimals IS NULL)))),
    CONSTRAINT ck_chain_assets_native_key CHECK ((((standard)::text <> 'native'::text) OR (asset_key = 'native'::text)))
);


ALTER TABLE public.chain_assets OWNER TO fiatless_schema_owner;

--
-- Name: chains; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.chains (
    id uuid NOT NULL,
    code character varying(100) NOT NULL,
    name character varying(255) NOT NULL,
    symbol character varying(50) NOT NULL,
    native_coin_id uuid,
    logo_url text,
    is_active boolean DEFAULT true NOT NULL,
    meta jsonb,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);


ALTER TABLE public.chains OWNER TO fiatless_schema_owner;

--
-- Name: coins; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.coins (
    id uuid NOT NULL,
    code character varying(100) NOT NULL,
    name character varying(255) NOT NULL,
    symbol character varying(50) NOT NULL,
    logo_url text,
    yahoo_symbol character varying(50),
    is_active boolean DEFAULT true NOT NULL,
    meta jsonb,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);


ALTER TABLE public.coins OWNER TO fiatless_schema_owner;

--
-- Name: confirmation_policies; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.confirmation_policies (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    version bigint NOT NULL,
    mode character varying(32) NOT NULL,
    required_confirmation_count bigint,
    target_phase character varying(32),
    created_by character varying(255) NOT NULL,
    change_reason text NOT NULL,
    activated_at timestamp(6) with time zone NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_confirmation_policies_configuration CHECK (((((mode)::text = 'count'::text) AND (required_confirmation_count IS NOT NULL) AND (required_confirmation_count > 0) AND (target_phase IS NULL)) OR (((mode)::text = 'safe_tag'::text) AND (required_confirmation_count IS NULL) AND ((target_phase)::text = 'safe'::text)) OR (((mode)::text = 'finalized_tag'::text) AND (required_confirmation_count IS NULL) AND ((target_phase)::text = 'finalized'::text)) OR (((mode)::text = 'commitment'::text) AND (required_confirmation_count IS NULL) AND ((target_phase)::text = ANY (ARRAY[('confirmed'::character varying)::text, ('finalized'::character varying)::text]))) OR (((mode)::text = 'validated'::text) AND (required_confirmation_count IS NULL) AND ((target_phase)::text = 'validated'::text)))),
    CONSTRAINT confirmation_policies_change_reason_check CHECK ((btrim(change_reason) <> ''::text)),
    CONSTRAINT confirmation_policies_check CHECK ((activated_at >= created_at)),
    CONSTRAINT confirmation_policies_created_by_check CHECK ((btrim((created_by)::text) <> ''::text)),
    CONSTRAINT confirmation_policies_mode_check CHECK (((mode)::text = ANY (ARRAY[('count'::character varying)::text, ('safe_tag'::character varying)::text, ('finalized_tag'::character varying)::text, ('commitment'::character varying)::text, ('validated'::character varying)::text]))),
    CONSTRAINT confirmation_policies_version_check CHECK ((version > 0))
);


ALTER TABLE public.confirmation_policies OWNER TO fiatless_schema_owner;

--
-- Name: confirmation_policy_heads; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.confirmation_policy_heads (
    blockchain_id uuid NOT NULL,
    policy_id uuid NOT NULL,
    policy_version bigint NOT NULL,
    activated_by character varying(255) NOT NULL,
    activation_reason text NOT NULL,
    activated_at timestamp(6) with time zone NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT confirmation_policy_heads_activated_by_check CHECK ((btrim((activated_by)::text) <> ''::text)),
    CONSTRAINT confirmation_policy_heads_activation_reason_check CHECK ((btrim(activation_reason) <> ''::text)),
    CONSTRAINT confirmation_policy_heads_check CHECK ((activated_at >= created_at)),
    CONSTRAINT confirmation_policy_heads_check1 CHECK ((updated_at >= created_at))
);


ALTER TABLE public.confirmation_policy_heads OWNER TO fiatless_schema_owner;

--
-- Name: deposit_wallet_requested_assets; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.deposit_wallet_requested_assets (
    deposit_wallet_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    allowlist_revision bigint NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT deposit_wallet_requested_assets_allowlist_revision_check CHECK ((allowlist_revision > 0))
);


ALTER TABLE public.deposit_wallet_requested_assets OWNER TO fiatless_schema_owner;

--
-- Name: deposit_wallets; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.deposit_wallets (
    id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    wallet_id uuid,
    external_id character varying(255) NOT NULL,
    requested_address_type character varying(32) NOT NULL,
    actual_address_type character varying(32),
    address text,
    routing_tag bigint,
    status character varying(16) DEFAULT 'queued'::character varying NOT NULL,
    history_sync_status character varying(16) DEFAULT 'pending'::character varying NOT NULL,
    history_sync_failure_code character varying(100),
    history_sync_failure_message text,
    history_sync_failure_retryable boolean,
    history_sync_completed_at timestamp(6) with time zone,
    attempt_count integer DEFAULT 0 NOT NULL,
    max_attempts integer DEFAULT 10 NOT NULL,
    next_attempt_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP,
    last_attempt_at timestamp(6) with time zone,
    lease_owner character varying(255),
    lease_acquired_at timestamp(6) with time zone,
    lease_expires_at timestamp(6) with time zone,
    last_error text,
    last_error_at timestamp(6) with time zone,
    failure_code character varying(100),
    failure_message text,
    failure_retryable boolean,
    completed_at timestamp(6) with time zone,
    requested_by character varying(255) NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    history_enrollment_attempts integer DEFAULT 0 NOT NULL,
    history_enrollment_error text,
    history_enrollment_error_at timestamp(6) with time zone,
    CONSTRAINT ck_deposit_wallets_allocation CHECK (((((status)::text = 'active'::text) AND (wallet_id IS NOT NULL) AND (address IS NOT NULL) AND (btrim(address) <> ''::text) AND (actual_address_type IS NOT NULL) AND (btrim((actual_address_type)::text) <> ''::text) AND (completed_at IS NOT NULL)) OR (((status)::text <> 'active'::text) AND (wallet_id IS NULL) AND (address IS NULL) AND (actual_address_type IS NULL) AND (routing_tag IS NULL)))),
    CONSTRAINT ck_deposit_wallets_attempts CHECK ((attempt_count <= max_attempts)),
    CONSTRAINT ck_deposit_wallets_error CHECK ((((last_error IS NULL) AND (last_error_at IS NULL)) OR ((last_error IS NOT NULL) AND (btrim(last_error) <> ''::text) AND (last_error_at IS NOT NULL)))),
    CONSTRAINT ck_deposit_wallets_history_enrollment_attempts CHECK ((history_enrollment_attempts >= 0)),
    CONSTRAINT ck_deposit_wallets_history_enrollment_error CHECK ((((history_enrollment_error IS NULL) AND (history_enrollment_error_at IS NULL)) OR ((history_enrollment_error IS NOT NULL) AND (btrim(history_enrollment_error) <> ''::text) AND (history_enrollment_error_at IS NOT NULL)))),
    CONSTRAINT ck_deposit_wallets_history_result CHECK (((((history_sync_status)::text = 'failed'::text) AND (history_sync_failure_code IS NOT NULL) AND (btrim((history_sync_failure_code)::text) <> ''::text) AND (history_sync_failure_message IS NOT NULL) AND (btrim(history_sync_failure_message) <> ''::text) AND (history_sync_failure_retryable IS NOT NULL) AND (history_sync_completed_at IS NULL)) OR (((history_sync_status)::text = 'completed'::text) AND (history_sync_failure_code IS NULL) AND (history_sync_failure_message IS NULL) AND (history_sync_failure_retryable IS NULL) AND (history_sync_completed_at IS NOT NULL)) OR (((history_sync_status)::text = ANY (ARRAY[('pending'::character varying)::text, ('running'::character varying)::text])) AND (history_sync_failure_code IS NULL) AND (history_sync_failure_message IS NULL) AND (history_sync_failure_retryable IS NULL) AND (history_sync_completed_at IS NULL)))),
    CONSTRAINT ck_deposit_wallets_lease CHECK (((((status)::text = 'allocating'::text) AND (lease_owner IS NOT NULL) AND (btrim((lease_owner)::text) <> ''::text) AND (lease_acquired_at IS NOT NULL) AND (lease_expires_at IS NOT NULL) AND (lease_expires_at > lease_acquired_at)) OR (((status)::text <> 'allocating'::text) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)))),
    CONSTRAINT ck_deposit_wallets_public_failure CHECK (((((status)::text = 'failed'::text) AND (failure_code IS NOT NULL) AND (btrim((failure_code)::text) <> ''::text) AND (failure_message IS NOT NULL) AND (btrim(failure_message) <> ''::text) AND (failure_retryable IS NOT NULL)) OR (((status)::text <> 'failed'::text) AND (failure_code IS NULL) AND (failure_message IS NULL) AND (failure_retryable IS NULL)))),
    CONSTRAINT ck_deposit_wallets_queue CHECK (((((status)::text = 'queued'::text) AND (next_attempt_at IS NOT NULL)) OR (((status)::text <> 'queued'::text) AND (next_attempt_at IS NULL)))),
    CONSTRAINT ck_deposit_wallets_terminal CHECK (((((status)::text = ANY (ARRAY[('active'::character varying)::text, ('failed'::character varying)::text])) AND (completed_at IS NOT NULL)) OR (((status)::text <> ALL (ARRAY[('active'::character varying)::text, ('failed'::character varying)::text])) AND (completed_at IS NULL)))),
    CONSTRAINT deposit_wallets_attempt_count_check CHECK ((attempt_count >= 0)),
    CONSTRAINT deposit_wallets_check CHECK (((last_attempt_at IS NULL) OR (last_attempt_at >= created_at))),
    CONSTRAINT deposit_wallets_check1 CHECK (((last_error_at IS NULL) OR (last_error_at >= created_at))),
    CONSTRAINT deposit_wallets_check2 CHECK (((history_sync_completed_at IS NULL) OR (history_sync_completed_at >= created_at))),
    CONSTRAINT deposit_wallets_check3 CHECK (((completed_at IS NULL) OR (completed_at >= created_at))),
    CONSTRAINT deposit_wallets_check4 CHECK ((updated_at >= created_at)),
    CONSTRAINT deposit_wallets_external_id_check CHECK ((btrim((external_id)::text) <> ''::text)),
    CONSTRAINT deposit_wallets_history_sync_status_check CHECK (((history_sync_status)::text = ANY (ARRAY[('pending'::character varying)::text, ('running'::character varying)::text, ('completed'::character varying)::text, ('failed'::character varying)::text]))),
    CONSTRAINT deposit_wallets_max_attempts_check CHECK ((max_attempts > 0)),
    CONSTRAINT deposit_wallets_requested_address_type_check CHECK ((btrim((requested_address_type)::text) <> ''::text)),
    CONSTRAINT deposit_wallets_requested_by_check CHECK ((btrim((requested_by)::text) <> ''::text)),
    CONSTRAINT deposit_wallets_routing_tag_check CHECK (((routing_tag >= 0) AND (routing_tag <= '4294967295'::bigint))),
    CONSTRAINT deposit_wallets_status_check CHECK (((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('allocating'::character varying)::text, ('active'::character varying)::text, ('failed'::character varying)::text])))
);


ALTER TABLE public.deposit_wallets OWNER TO fiatless_schema_owner;

--
-- Name: projects; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.projects (
    id uuid NOT NULL,
    slug character varying(100) NOT NULL,
    name character varying(255) NOT NULL,
    status character varying(16) DEFAULT 'active'::character varying NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    rate_limit_per_minute integer DEFAULT 1200 NOT NULL,
    CONSTRAINT ck_projects_rate_limit CHECK ((rate_limit_per_minute > 0)),
    CONSTRAINT projects_check CHECK ((updated_at >= created_at)),
    CONSTRAINT projects_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT projects_name_check CHECK ((btrim((name)::text) <> ''::text)),
    CONSTRAINT projects_slug_check CHECK ((((slug)::text = lower((slug)::text)) AND (btrim((slug)::text) <> ''::text))),
    CONSTRAINT projects_status_check CHECK (((status)::text = ANY (ARRAY[('active'::character varying)::text, ('suspended'::character varying)::text])))
);


ALTER TABLE public.projects OWNER TO fiatless_schema_owner;

--
-- Name: tokens; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.tokens (
    id uuid NOT NULL,
    coin_id uuid NOT NULL,
    contract_address character varying(255),
    type character varying(50),
    name character varying(255) NOT NULL,
    symbol character varying(50) NOT NULL,
    decimals integer NOT NULL,
    blockchain_id uuid NOT NULL,
    logo_url text,
    yahoo_symbol character varying(50),
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);


ALTER TABLE public.tokens OWNER TO fiatless_schema_owner;

--
-- Name: wallet_meta; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.wallet_meta (
    id uuid NOT NULL,
    main_wallet character varying(255) NOT NULL,
    blockchain_id uuid NOT NULL,
    last_index integer DEFAULT 0 NOT NULL
);


ALTER TABLE public.wallet_meta OWNER TO fiatless_schema_owner;

--
-- Name: wallets; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.wallets (
    id uuid NOT NULL,
    address character varying(255) NOT NULL,
    meta_id uuid NOT NULL,
    index integer NOT NULL,
    derivation_path character varying(255) NOT NULL,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);


ALTER TABLE public.wallets OWNER TO fiatless_schema_owner;

--
-- Name: idx_blockchains_chain_id; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_blockchains_chain_id ON public.blockchains USING btree (chain_id);

--
-- Name: idx_chain_asset_states_listing; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_chain_asset_states_listing ON public.chain_asset_states USING btree (blockchain_id, state, created_at DESC, chain_asset_id DESC);

--
-- Name: idx_chain_assets_coin; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_chain_assets_coin ON public.chain_assets USING btree (coin_id, blockchain_id, id);

--
-- Name: idx_confirmation_policies_chain_activation; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_confirmation_policies_chain_activation ON public.confirmation_policies USING btree (blockchain_id, activated_at DESC, version DESC);

--
-- Name: idx_confirmation_policy_heads_policy; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_confirmation_policy_heads_policy ON public.confirmation_policy_heads USING btree (policy_id, policy_version, blockchain_id);

--
-- Name: idx_deposit_requested_assets_asset; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_deposit_requested_assets_asset ON public.deposit_wallet_requested_assets USING btree (chain_asset_id, deposit_wallet_id);

--
-- Name: idx_deposit_wallets_expired_lease; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_deposit_wallets_expired_lease ON public.deposit_wallets USING btree (lease_expires_at, id) WHERE ((status)::text = 'allocating'::text);

--
-- Name: idx_deposit_wallets_history_enrollment; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_deposit_wallets_history_enrollment ON public.deposit_wallets USING btree (blockchain_id, history_enrollment_attempts, created_at, id) WHERE (((status)::text = 'active'::text) AND ((history_sync_status)::text = 'pending'::text));

--
-- Name: idx_deposit_wallets_listing; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_deposit_wallets_listing ON public.deposit_wallets USING btree (project_id, created_at DESC, id DESC);

--
-- Name: idx_deposit_wallets_ready; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_deposit_wallets_ready ON public.deposit_wallets USING btree (next_attempt_at, created_at, id) WHERE ((status)::text = 'queued'::text);

--
-- Name: idx_tokens_blockchain_id; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_tokens_blockchain_id ON public.tokens USING btree (blockchain_id);

--
-- Name: idx_tokens_coin_id; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_tokens_coin_id ON public.tokens USING btree (coin_id);

--
-- Name: idx_tokens_contract_address; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_tokens_contract_address ON public.tokens USING btree (contract_address);

--
-- Name: idx_tokens_symbol; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_tokens_symbol ON public.tokens USING btree (symbol);

--
-- Name: idx_wallets_address; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_wallets_address ON public.wallets USING btree (address);

--
-- Name: uq_blockchains_chain_network; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_blockchains_chain_network ON public.blockchains USING btree (chain_id, network);

--
-- Name: uq_tokens_blockchain_contract; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_tokens_blockchain_contract ON public.tokens USING btree (blockchain_id, COALESCE(contract_address, ''::character varying));

--
-- Name: uq_tokens_id_blockchain; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_tokens_id_blockchain ON public.tokens USING btree (id, blockchain_id);

--
-- Name: uq_wallet_meta_blockchain; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_wallet_meta_blockchain ON public.wallet_meta USING btree (blockchain_id);

--
-- Name: uq_wallet_meta_blockchain_main_wallet; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_wallet_meta_blockchain_main_wallet ON public.wallet_meta USING btree (blockchain_id, main_wallet);

--
-- Name: uq_wallets_meta_address; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_wallets_meta_address ON public.wallets USING btree (meta_id, address);

--
-- Name: uq_wallets_meta_index; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_wallets_meta_index ON public.wallets USING btree (meta_id, index);

COMMIT;
