BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 2 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- v1 baseline version 2 — canonical chain history discovery.
--
-- Part of the compact baseline that replaced versions 1-112. The audited
-- pre-squash stream is tag legacy-migration-baseline-v0; this file is the
-- END STATE of the objects it owns, not a replay of how they got there.

--
-- Name: blockchain_parses; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.blockchain_parses (
    blockchain_id uuid NOT NULL,
    last_block_number bigint,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);


ALTER TABLE public.blockchain_parses OWNER TO fiatless_schema_owner;

--
-- Name: chain_blocks; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.chain_blocks (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    "position" bigint NOT NULL,
    block_hash text,
    parent_hash text,
    block_time timestamp with time zone,
    status character varying(16) NOT NULL,
    finality character varying(16) NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT chain_blocks_finality_check CHECK (((finality)::text = ANY (ARRAY[('provisional'::character varying)::text, ('confirmed'::character varying)::text, ('finalized'::character varying)::text]))),
    CONSTRAINT chain_blocks_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT chain_blocks_position_check CHECK (("position" >= 0)),
    CONSTRAINT chain_blocks_status_check CHECK (((status)::text = ANY (ARRAY[('observed'::character varying)::text, ('canonical'::character varying)::text, ('orphaned'::character varying)::text, ('skipped'::character varying)::text]))),
    CONSTRAINT ck_chain_blocks_hash CHECK (((((status)::text = 'skipped'::text) AND (block_hash IS NULL)) OR (((status)::text <> 'skipped'::text) AND (block_hash IS NOT NULL) AND (btrim(block_hash) <> ''::text))))
);


ALTER TABLE public.chain_blocks OWNER TO fiatless_schema_owner;

--
-- Name: chain_effects; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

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
    kind character varying(32) NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT chain_effects_address_check CHECK ((btrim(address) <> ''::text)),
    CONSTRAINT chain_effects_amount_check CHECK (((amount <> (0)::numeric) AND ((amount)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])))),
    CONSTRAINT chain_effects_effect_index_check CHECK ((effect_index >= 0)),
    CONSTRAINT chain_effects_effect_key_check CHECK ((btrim(effect_key) <> ''::text)),
    CONSTRAINT chain_effects_kind_check CHECK (((kind)::text = ANY (ARRAY[('balance_delta'::character varying)::text, ('fee'::character varying)::text, ('utxo_created'::character varying)::text, ('utxo_spent'::character varying)::text]))),
    CONSTRAINT chain_effects_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT chain_effects_raw_amount_check CHECK ((btrim(raw_amount) <> ''::text))
);


ALTER TABLE public.chain_effects OWNER TO fiatless_schema_owner;

--
-- Name: chain_event_observations; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.chain_event_observations (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_event_id uuid NOT NULL,
    source character varying(16) NOT NULL,
    provider character varying(100) NOT NULL,
    observation_key text NOT NULL,
    block_position bigint NOT NULL,
    block_hash text NOT NULL,
    content_hash bytea NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    first_observed_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    last_observed_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT chain_event_observations_block_hash_check CHECK ((btrim(block_hash) <> ''::text)),
    CONSTRAINT chain_event_observations_block_position_check CHECK ((block_position >= 0)),
    CONSTRAINT chain_event_observations_check CHECK ((last_observed_at >= first_observed_at)),
    CONSTRAINT chain_event_observations_content_hash_check CHECK ((octet_length(content_hash) = 32)),
    CONSTRAINT chain_event_observations_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT chain_event_observations_observation_key_check CHECK ((btrim(observation_key) <> ''::text)),
    CONSTRAINT chain_event_observations_provider_check CHECK ((btrim((provider)::text) <> ''::text)),
    CONSTRAINT chain_event_observations_source_check CHECK (((source)::text = ANY (ARRAY[('node'::character varying)::text, ('indexer'::character varying)::text])))
);


ALTER TABLE public.chain_event_observations OWNER TO fiatless_schema_owner;

--
-- Name: chain_events; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.chain_events (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    block_id uuid,
    block_position bigint,
    block_hash text,
    event_key text NOT NULL,
    tx_id text NOT NULL,
    event_kind character varying(64) NOT NULL,
    source character varying(16) NOT NULL,
    status character varying(16) NOT NULL,
    finality character varying(16) NOT NULL,
    allowlist_revision bigint NOT NULL,
    event_time timestamp with time zone,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    chain_transaction_id uuid,
    CONSTRAINT chain_events_block_position_check CHECK ((block_position >= 0)),
    CONSTRAINT chain_events_event_key_check CHECK ((btrim(event_key) <> ''::text)),
    CONSTRAINT chain_events_event_kind_check CHECK ((btrim((event_kind)::text) <> ''::text)),
    CONSTRAINT chain_events_finality_check CHECK (((finality)::text = ANY (ARRAY[('provisional'::character varying)::text, ('confirmed'::character varying)::text, ('finalized'::character varying)::text]))),
    CONSTRAINT chain_events_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT chain_events_source_check CHECK (((source)::text = ANY (ARRAY[('node'::character varying)::text, ('indexer'::character varying)::text]))),
    CONSTRAINT chain_events_status_check CHECK (((status)::text = ANY (ARRAY[('observed'::character varying)::text, ('canonical'::character varying)::text, ('orphaned'::character varying)::text]))),
    CONSTRAINT chain_events_tx_id_check CHECK ((btrim(tx_id) <> ''::text)),
    CONSTRAINT ck_chain_events_node_block CHECK ((((source)::text <> 'node'::text) OR (block_id IS NOT NULL)))
);


ALTER TABLE public.chain_events OWNER TO fiatless_schema_owner;

--
-- Name: chain_ingest_conflicts; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.chain_ingest_conflicts (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    event_key text NOT NULL,
    incumbent_source character varying(16) NOT NULL,
    observed_source character varying(16) NOT NULL,
    incumbent_content_hash bytea NOT NULL,
    observed_content_hash bytea NOT NULL,
    status character varying(16) DEFAULT 'open'::character varying NOT NULL,
    details jsonb DEFAULT '{}'::jsonb NOT NULL,
    detected_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    resolved_at timestamp(6) with time zone,
    resolved_by character varying(255),
    resolution text,
    CONSTRAINT chain_ingest_conflicts_check CHECK (((resolved_at IS NULL) OR (resolved_at >= detected_at))),
    CONSTRAINT chain_ingest_conflicts_check1 CHECK ((incumbent_content_hash <> observed_content_hash)),
    CONSTRAINT chain_ingest_conflicts_details_check CHECK ((jsonb_typeof(details) = 'object'::text)),
    CONSTRAINT chain_ingest_conflicts_event_key_check CHECK ((btrim(event_key) <> ''::text)),
    CONSTRAINT chain_ingest_conflicts_incumbent_content_hash_check CHECK ((octet_length(incumbent_content_hash) = 32)),
    CONSTRAINT chain_ingest_conflicts_incumbent_source_check CHECK (((incumbent_source)::text = ANY (ARRAY[('node'::character varying)::text, ('indexer'::character varying)::text]))),
    CONSTRAINT chain_ingest_conflicts_observed_content_hash_check CHECK ((octet_length(observed_content_hash) = 32)),
    CONSTRAINT chain_ingest_conflicts_observed_source_check CHECK (((observed_source)::text = ANY (ARRAY[('node'::character varying)::text, ('indexer'::character varying)::text]))),
    CONSTRAINT chain_ingest_conflicts_status_check CHECK (((status)::text = ANY (ARRAY[('open'::character varying)::text, ('resolved'::character varying)::text, ('rejected'::character varying)::text]))),
    CONSTRAINT ck_chain_ingest_conflicts_resolution CHECK (((((status)::text = 'open'::text) AND (resolved_at IS NULL) AND (resolved_by IS NULL) AND (resolution IS NULL)) OR (((status)::text = ANY (ARRAY[('resolved'::character varying)::text, ('rejected'::character varying)::text])) AND (resolved_at IS NOT NULL) AND (resolved_by IS NOT NULL) AND (btrim((resolved_by)::text) <> ''::text) AND (resolution IS NOT NULL) AND (btrim(resolution) <> ''::text))))
);


ALTER TABLE public.chain_ingest_conflicts OWNER TO fiatless_schema_owner;

--
-- Name: chain_sync_checkpoints; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.chain_sync_checkpoints (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    stream character varying(100) NOT NULL,
    next_position bigint NOT NULL,
    last_block_id uuid,
    last_block_hash text,
    allowlist_revision bigint NOT NULL,
    version bigint DEFAULT 0 NOT NULL,
    lease_owner character varying(255),
    lease_expires_at timestamp with time zone,
    last_error text,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    lease_acquired_at timestamp(6) with time zone,
    observed_position bigint,
    observed_hash text,
    safe_position bigint,
    safe_hash text,
    finalized_position bigint,
    finalized_hash text,
    node_heads_observed_at timestamp(6) with time zone,
    last_successful_scan_at timestamp(6) with time zone,
    scanner_stale boolean DEFAULT true NOT NULL,
    scanner_lag bigint,
    halted_at timestamp(6) with time zone,
    halt_reason character varying(100),
    CONSTRAINT chain_sync_checkpoints_finalized_position_check CHECK ((finalized_position >= 0)),
    CONSTRAINT chain_sync_checkpoints_next_position_check CHECK ((next_position >= 0)),
    CONSTRAINT chain_sync_checkpoints_observed_position_check CHECK ((observed_position >= 0)),
    CONSTRAINT chain_sync_checkpoints_safe_position_check CHECK ((safe_position >= 0)),
    CONSTRAINT chain_sync_checkpoints_scanner_lag_check CHECK ((scanner_lag >= 0)),
    CONSTRAINT chain_sync_checkpoints_stream_check CHECK ((btrim((stream)::text) <> ''::text)),
    CONSTRAINT chain_sync_checkpoints_version_check CHECK ((version >= 0)),
    CONSTRAINT ck_chain_sync_checkpoints_heads CHECK ((((observed_position IS NULL) AND (observed_hash IS NULL) AND (safe_position IS NULL) AND (safe_hash IS NULL) AND (finalized_position IS NULL) AND (finalized_hash IS NULL) AND (node_heads_observed_at IS NULL)) OR ((observed_position IS NOT NULL) AND (observed_hash IS NOT NULL) AND (btrim(observed_hash) <> ''::text) AND (node_heads_observed_at IS NOT NULL) AND ((safe_position IS NULL) OR ((safe_hash IS NOT NULL) AND (btrim(safe_hash) <> ''::text) AND (safe_position <= observed_position))) AND ((finalized_position IS NULL) OR ((finalized_hash IS NOT NULL) AND (btrim(finalized_hash) <> ''::text) AND (finalized_position <= COALESCE(safe_position, observed_position)))) AND ((safe_position IS NOT NULL) OR (safe_hash IS NULL)) AND ((finalized_position IS NOT NULL) OR (finalized_hash IS NULL))))),
    CONSTRAINT ck_chain_sync_checkpoints_lease CHECK ((((lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)) OR ((lease_owner IS NOT NULL) AND (btrim((lease_owner)::text) <> ''::text) AND (lease_acquired_at IS NOT NULL) AND (lease_expires_at IS NOT NULL) AND (lease_expires_at > lease_acquired_at)))),
    CONSTRAINT ck_chain_sync_checkpoints_scan_health CHECK ((((last_successful_scan_at IS NULL) OR (node_heads_observed_at IS NOT NULL)) AND (((halted_at IS NULL) AND (halt_reason IS NULL)) OR ((halted_at IS NOT NULL) AND (halt_reason IS NOT NULL) AND (btrim((halt_reason)::text) <> ''::text)))))
);


ALTER TABLE public.chain_sync_checkpoints OWNER TO fiatless_schema_owner;

--
-- Name: chain_transactions; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.chain_transactions (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    tx_hash text NOT NULL,
    inclusion_block_id uuid,
    inclusion_position bigint,
    inclusion_block_hash text,
    state character varying(16) NOT NULL,
    effective_policy_id uuid NOT NULL,
    effective_policy_version bigint NOT NULL,
    confirmation_mode character varying(32) NOT NULL,
    required_confirmation_count bigint,
    target_phase character varying(32),
    current_confirmation_count bigint,
    remaining_confirmation_count bigint,
    progress_percent smallint,
    required_position bigint,
    processed_position bigint,
    current_phase character varying(32),
    confirmation_calculated_at timestamp(6) with time zone NOT NULL,
    scanner_stale boolean DEFAULT true NOT NULL,
    scanner_lag bigint,
    fee numeric,
    raw_fee text,
    sender_address text,
    recipient_address text,
    confirmed_at timestamp(6) with time zone,
    reverted_at timestamp(6) with time zone,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    succeeded boolean,
    canonicality_generation bigint DEFAULT 0 NOT NULL,
    CONSTRAINT chain_transactions_canonicality_generation_check CHECK ((canonicality_generation >= 0)),
    CONSTRAINT chain_transactions_check CHECK ((confirmation_calculated_at >= created_at)),
    CONSTRAINT chain_transactions_check1 CHECK (((confirmed_at IS NULL) OR (confirmed_at >= created_at))),
    CONSTRAINT chain_transactions_check2 CHECK (((reverted_at IS NULL) OR (reverted_at >= created_at))),
    CONSTRAINT chain_transactions_check3 CHECK ((updated_at >= created_at)),
    CONSTRAINT chain_transactions_confirmation_mode_check CHECK (((confirmation_mode)::text = ANY (ARRAY[('count'::character varying)::text, ('safe_tag'::character varying)::text, ('finalized_tag'::character varying)::text, ('commitment'::character varying)::text, ('validated'::character varying)::text]))),
    CONSTRAINT chain_transactions_inclusion_position_check CHECK ((inclusion_position >= 0)),
    CONSTRAINT chain_transactions_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT chain_transactions_processed_position_check CHECK ((processed_position >= 0)),
    CONSTRAINT chain_transactions_required_position_check CHECK ((required_position >= 0)),
    CONSTRAINT chain_transactions_scanner_lag_check CHECK ((scanner_lag >= 0)),
    CONSTRAINT chain_transactions_state_check CHECK (((state)::text = ANY (ARRAY[('detected'::character varying)::text, ('confirming'::character varying)::text, ('confirmed'::character varying)::text, ('reverted'::character varying)::text]))),
    CONSTRAINT chain_transactions_tx_hash_check CHECK ((btrim(tx_hash) <> ''::text)),
    CONSTRAINT ck_chain_transactions_addresses CHECK ((((sender_address IS NULL) OR (btrim(sender_address) <> ''::text)) AND ((recipient_address IS NULL) OR (btrim(recipient_address) <> ''::text)))),
    CONSTRAINT ck_chain_transactions_calculation_shape CHECK (((((confirmation_mode)::text = 'count'::text) AND (current_confirmation_count IS NOT NULL) AND (current_confirmation_count >= 0) AND (remaining_confirmation_count IS NOT NULL) AND (remaining_confirmation_count >= 0) AND (progress_percent IS NOT NULL) AND ((progress_percent >= 0) AND (progress_percent <= 100)) AND (current_phase IS NULL) AND (((current_confirmation_count < required_confirmation_count) AND (remaining_confirmation_count = (required_confirmation_count - current_confirmation_count))) OR ((current_confirmation_count >= required_confirmation_count) AND (remaining_confirmation_count = 0))) AND ((progress_percent)::numeric = LEAST((100)::numeric, floor((((current_confirmation_count)::numeric * (100)::numeric) / (NULLIF(required_confirmation_count, 0))::numeric)))) AND ((((state)::text = 'reverted'::text) AND (required_position IS NULL)) OR (((state)::text <> 'reverted'::text) AND (((inclusion_position IS NULL) AND (required_position IS NULL)) OR ((inclusion_position IS NOT NULL) AND (required_position = ((inclusion_position + required_confirmation_count) - 1))))))) OR (((confirmation_mode)::text <> 'count'::text) AND (current_confirmation_count IS NULL) AND (remaining_confirmation_count IS NULL) AND (progress_percent IS NULL) AND (required_position IS NULL) AND (current_phase IS NOT NULL) AND ((((confirmation_mode)::text = ANY (ARRAY[('safe_tag'::character varying)::text, ('finalized_tag'::character varying)::text])) AND ((current_phase)::text = ANY (ARRAY[('pending'::character varying)::text, ('included'::character varying)::text, ('safe'::character varying)::text, ('finalized'::character varying)::text]))) OR (((confirmation_mode)::text = 'commitment'::text) AND ((current_phase)::text = ANY (ARRAY[('pending'::character varying)::text, ('processed'::character varying)::text, ('confirmed'::character varying)::text, ('finalized'::character varying)::text]))) OR (((confirmation_mode)::text = 'validated'::text) AND ((current_phase)::text = ANY (ARRAY[('pending_validation'::character varying)::text, ('validated'::character varying)::text]))))))),
    CONSTRAINT ck_chain_transactions_confirmation_state CHECK (((((confirmation_mode)::text = 'count'::text) AND ((((state)::text = ANY (ARRAY[('detected'::character varying)::text, ('reverted'::character varying)::text])) AND (current_confirmation_count = 0)) OR (((state)::text = 'confirming'::text) AND (current_confirmation_count > 0) AND (current_confirmation_count < required_confirmation_count)) OR (((state)::text = 'confirmed'::text) AND (current_confirmation_count >= required_confirmation_count)))) OR (((confirmation_mode)::text <> 'count'::text) AND (((state)::text = 'reverted'::text) OR (((state)::text = 'detected'::text) AND ((((confirmation_mode)::text = ANY (ARRAY[('safe_tag'::character varying)::text, ('finalized_tag'::character varying)::text, ('commitment'::character varying)::text])) AND ((current_phase)::text = 'pending'::text)) OR (((confirmation_mode)::text = 'validated'::text) AND ((current_phase)::text = 'pending_validation'::text)))) OR (((state)::text = 'confirming'::text) AND ((((confirmation_mode)::text = 'safe_tag'::text) AND ((current_phase)::text = 'included'::text)) OR (((confirmation_mode)::text = 'finalized_tag'::text) AND ((current_phase)::text = ANY (ARRAY[('included'::character varying)::text, ('safe'::character varying)::text]))) OR (((confirmation_mode)::text = 'commitment'::text) AND ((((target_phase)::text = 'confirmed'::text) AND ((current_phase)::text = 'processed'::text)) OR (((target_phase)::text = 'finalized'::text) AND ((current_phase)::text = ANY (ARRAY[('processed'::character varying)::text, ('confirmed'::character varying)::text]))))))) OR (((state)::text = 'confirmed'::text) AND ((((confirmation_mode)::text = 'safe_tag'::text) AND ((current_phase)::text = ANY (ARRAY[('safe'::character varying)::text, ('finalized'::character varying)::text]))) OR (((confirmation_mode)::text = 'finalized_tag'::text) AND ((current_phase)::text = 'finalized'::text)) OR (((confirmation_mode)::text = 'commitment'::text) AND ((((target_phase)::text = 'confirmed'::text) AND ((current_phase)::text = ANY (ARRAY[('confirmed'::character varying)::text, ('finalized'::character varying)::text]))) OR (((target_phase)::text = 'finalized'::text) AND ((current_phase)::text = 'finalized'::text)))) OR (((confirmation_mode)::text = 'validated'::text) AND ((current_phase)::text = 'validated'::text)))))))),
    CONSTRAINT ck_chain_transactions_fee CHECK ((((fee IS NULL) AND (raw_fee IS NULL)) OR ((fee IS NOT NULL) AND (fee >= (0)::numeric) AND ((fee)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (raw_fee IS NOT NULL) AND (btrim(raw_fee) <> ''::text)))),
    CONSTRAINT ck_chain_transactions_included_state CHECK ((((state)::text <> ALL (ARRAY[('confirming'::character varying)::text, ('confirmed'::character varying)::text])) OR (inclusion_position IS NOT NULL))),
    CONSTRAINT ck_chain_transactions_inclusion CHECK (((((state)::text = 'reverted'::text) AND (inclusion_block_id IS NULL) AND (inclusion_position IS NULL) AND (inclusion_block_hash IS NULL)) OR (((state)::text <> 'reverted'::text) AND ((inclusion_block_id IS NULL) OR ((inclusion_position IS NOT NULL) AND (inclusion_block_hash IS NOT NULL)))))),
    CONSTRAINT ck_chain_transactions_snapshot CHECK (((((confirmation_mode)::text = 'count'::text) AND (required_confirmation_count IS NOT NULL) AND (required_confirmation_count > 0) AND (target_phase IS NULL)) OR (((confirmation_mode)::text = 'safe_tag'::text) AND (required_confirmation_count IS NULL) AND ((target_phase)::text = 'safe'::text)) OR (((confirmation_mode)::text = 'finalized_tag'::text) AND (required_confirmation_count IS NULL) AND ((target_phase)::text = 'finalized'::text)) OR (((confirmation_mode)::text = 'commitment'::text) AND (required_confirmation_count IS NULL) AND ((target_phase)::text = ANY (ARRAY[('confirmed'::character varying)::text, ('finalized'::character varying)::text]))) OR (((confirmation_mode)::text = 'validated'::text) AND (required_confirmation_count IS NULL) AND ((target_phase)::text = 'validated'::text)))),
    CONSTRAINT ck_chain_transactions_state_timestamps CHECK (((((state)::text = ANY (ARRAY[('detected'::character varying)::text, ('confirming'::character varying)::text])) AND (confirmed_at IS NULL) AND (reverted_at IS NULL)) OR (((state)::text = 'confirmed'::text) AND (confirmed_at IS NOT NULL) AND (reverted_at IS NULL)) OR (((state)::text = 'reverted'::text) AND (reverted_at IS NOT NULL) AND ((confirmed_at IS NULL) OR (reverted_at >= confirmed_at)))))
);


ALTER TABLE public.chain_transactions OWNER TO fiatless_schema_owner;

--
-- Name: history_backfill_job_assets; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.history_backfill_job_assets (
    history_backfill_job_id uuid NOT NULL,
    deposit_wallet_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    allowlist_revision bigint NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT history_backfill_job_assets_allowlist_revision_check CHECK ((allowlist_revision > 0))
);


ALTER TABLE public.history_backfill_job_assets OWNER TO fiatless_schema_owner;

--
-- Name: history_backfill_jobs; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.history_backfill_jobs (
    id uuid NOT NULL,
    project_id uuid NOT NULL,
    wallet_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    provider character varying(100) NOT NULL,
    stream character varying(100) NOT NULL,
    generation bigint DEFAULT 1 NOT NULL,
    frozen_upper_boundary jsonb,
    boundary_captured_at timestamp(6) with time zone,
    opaque_cursor jsonb DEFAULT '{}'::jsonb NOT NULL,
    allowlist_revision bigint NOT NULL,
    status character varying(16) DEFAULT 'pending'::character varying NOT NULL,
    attempt_count integer DEFAULT 0 NOT NULL,
    max_attempts integer DEFAULT 10 NOT NULL,
    next_attempt_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP,
    last_attempt_at timestamp(6) with time zone,
    lease_owner character varying(255),
    lease_acquired_at timestamp(6) with time zone,
    lease_expires_at timestamp(6) with time zone,
    last_error text,
    last_error_at timestamp(6) with time zone,
    completed_at timestamp(6) with time zone,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    job_protocol smallint DEFAULT 0 NOT NULL,
    deposit_wallet_id uuid,
    delivery_count bigint DEFAULT 0 NOT NULL,
    CONSTRAINT ck_history_backfill_jobs_attempts CHECK ((attempt_count <= max_attempts)),
    CONSTRAINT ck_history_backfill_jobs_boundary CHECK ((((frozen_upper_boundary IS NULL) AND (boundary_captured_at IS NULL)) OR ((frozen_upper_boundary IS NOT NULL) AND (jsonb_typeof(frozen_upper_boundary) = 'object'::text) AND (boundary_captured_at IS NOT NULL)))),
    CONSTRAINT ck_history_backfill_jobs_completed_boundary CHECK ((((status)::text <> 'completed'::text) OR (frozen_upper_boundary IS NOT NULL))),
    CONSTRAINT ck_history_backfill_jobs_error CHECK ((((last_error IS NULL) AND (last_error_at IS NULL)) OR ((last_error IS NOT NULL) AND (btrim(last_error) <> ''::text) AND (last_error_at IS NOT NULL)))),
    CONSTRAINT ck_history_backfill_jobs_lease CHECK (((((status)::text = 'running'::text) AND (lease_owner IS NOT NULL) AND (btrim((lease_owner)::text) <> ''::text) AND (lease_acquired_at IS NOT NULL) AND (lease_expires_at IS NOT NULL) AND (lease_expires_at > lease_acquired_at)) OR (((status)::text <> 'running'::text) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)))),
    CONSTRAINT ck_history_backfill_jobs_protocol CHECK ((((job_protocol = 0) AND (deposit_wallet_id IS NULL)) OR ((job_protocol = 1) AND (deposit_wallet_id IS NOT NULL) AND (frozen_upper_boundary IS NOT NULL) AND (boundary_captured_at IS NOT NULL)))),
    CONSTRAINT ck_history_backfill_jobs_retry CHECK (((((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('retry'::character varying)::text])) AND (next_attempt_at IS NOT NULL)) OR ((status)::text <> ALL (ARRAY[('pending'::character varying)::text, ('retry'::character varying)::text])))),
    CONSTRAINT ck_history_backfill_jobs_terminal CHECK (((((status)::text = ANY (ARRAY[('completed'::character varying)::text, ('failed'::character varying)::text, ('dead'::character varying)::text, ('cancelled'::character varying)::text])) AND (completed_at IS NOT NULL)) OR (((status)::text <> ALL (ARRAY[('completed'::character varying)::text, ('failed'::character varying)::text, ('dead'::character varying)::text, ('cancelled'::character varying)::text])) AND (completed_at IS NULL)))),
    CONSTRAINT history_backfill_jobs_allowlist_revision_check CHECK ((allowlist_revision > 0)),
    CONSTRAINT history_backfill_jobs_attempt_count_check CHECK ((attempt_count >= 0)),
    CONSTRAINT history_backfill_jobs_check CHECK (((boundary_captured_at IS NULL) OR (boundary_captured_at >= created_at))),
    CONSTRAINT history_backfill_jobs_check1 CHECK (((last_attempt_at IS NULL) OR (last_attempt_at >= created_at))),
    CONSTRAINT history_backfill_jobs_check2 CHECK (((last_error_at IS NULL) OR (last_error_at >= created_at))),
    CONSTRAINT history_backfill_jobs_check3 CHECK (((completed_at IS NULL) OR (completed_at >= created_at))),
    CONSTRAINT history_backfill_jobs_check4 CHECK ((updated_at >= created_at)),
    CONSTRAINT history_backfill_jobs_delivery_count_check CHECK ((delivery_count >= 0)),
    CONSTRAINT history_backfill_jobs_generation_check CHECK ((generation > 0)),
    CONSTRAINT history_backfill_jobs_job_protocol_check CHECK ((job_protocol = ANY (ARRAY[0, 1]))),
    CONSTRAINT history_backfill_jobs_max_attempts_check CHECK ((max_attempts > 0)),
    CONSTRAINT history_backfill_jobs_provider_check CHECK ((btrim((provider)::text) <> ''::text)),
    CONSTRAINT history_backfill_jobs_status_check CHECK (((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('running'::character varying)::text, ('retry'::character varying)::text, ('completed'::character varying)::text, ('failed'::character varying)::text, ('dead'::character varying)::text, ('cancelled'::character varying)::text]))),
    CONSTRAINT history_backfill_jobs_stream_check CHECK ((btrim((stream)::text) <> ''::text))
);


ALTER TABLE public.history_backfill_jobs OWNER TO fiatless_schema_owner;

--
-- Name: project_chain_transaction_roles; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.project_chain_transaction_roles (
    project_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    role character varying(16) NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT project_chain_transaction_roles_role_check CHECK (((role)::text = ANY (ARRAY[('deposit'::character varying)::text, ('withdrawal'::character varying)::text, ('sweep'::character varying)::text, ('manual'::character varying)::text])))
);


ALTER TABLE public.project_chain_transaction_roles OWNER TO fiatless_schema_owner;

--
-- Name: project_chain_transactions; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.project_chain_transactions (
    project_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    source character varying(16) NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT project_chain_transactions_source_check CHECK (((source)::text = ANY (ARRAY[('deposit'::character varying)::text, ('withdrawal'::character varying)::text, ('sweep'::character varying)::text, ('manual'::character varying)::text])))
);


ALTER TABLE public.project_chain_transactions OWNER TO fiatless_schema_owner;

--
-- Name: transactions; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.transactions (
    id uuid NOT NULL,
    tx_id character varying(255) NOT NULL,
    type character varying(255) NOT NULL,
    token_id uuid NOT NULL,
    to_address character varying(255) NOT NULL,
    amount numeric(38,18) NOT NULL,
    fee numeric(38,18) NOT NULL,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);


ALTER TABLE public.transactions OWNER TO fiatless_schema_owner;

--
-- Name: wallet_sync_cursors; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.wallet_sync_cursors (
    id uuid NOT NULL,
    provider character varying(50) NOT NULL,
    stream character varying(50) NOT NULL,
    blockchain_id uuid NOT NULL,
    wallet_id uuid,
    wallet_address character varying(255) NOT NULL,
    token_id uuid,
    token_contract character varying(255),
    last_block_number bigint,
    last_block_timestamp bigint,
    last_tx_id character varying(255),
    last_page_token character varying(512),
    backfill_completed_at timestamp without time zone,
    last_synced_at timestamp without time zone,
    last_error text,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);


ALTER TABLE public.wallet_sync_cursors OWNER TO fiatless_schema_owner;

--
-- Name: idx_chain_blocks_parent_hash; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_chain_blocks_parent_hash ON public.chain_blocks USING btree (blockchain_id, parent_hash);

--
-- Name: idx_chain_effects_asset_address; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_chain_effects_asset_address ON public.chain_effects USING btree (chain_asset_id, address);

--
-- Name: idx_chain_effects_wallet; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_chain_effects_wallet ON public.chain_effects USING btree (wallet_id) WHERE (wallet_id IS NOT NULL);

--
-- Name: idx_chain_event_observations_event; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_chain_event_observations_event ON public.chain_event_observations USING btree (chain_event_id, source, first_observed_at);

--
-- Name: idx_chain_events_block; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_chain_events_block ON public.chain_events USING btree (block_id);

--
-- Name: idx_chain_events_chain_transaction; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_chain_events_chain_transaction ON public.chain_events USING btree (chain_transaction_id) WHERE (chain_transaction_id IS NOT NULL);

--
-- Name: idx_chain_events_tx_id; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_chain_events_tx_id ON public.chain_events USING btree (blockchain_id, tx_id);

--
-- Name: idx_chain_ingest_conflicts_status; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_chain_ingest_conflicts_status ON public.chain_ingest_conflicts USING btree (status, detected_at, id);

--
-- Name: idx_chain_transactions_inclusion_block; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_chain_transactions_inclusion_block ON public.chain_transactions USING btree (inclusion_block_id) WHERE (inclusion_block_id IS NOT NULL);

--
-- Name: idx_chain_transactions_policy; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_chain_transactions_policy ON public.chain_transactions USING btree (effective_policy_id, effective_policy_version, blockchain_id);

--
-- Name: idx_chain_transactions_stale_scanner; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_chain_transactions_stale_scanner ON public.chain_transactions USING btree (blockchain_id, confirmation_calculated_at, id) WHERE scanner_stale;

--
-- Name: idx_chain_transactions_state; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_chain_transactions_state ON public.chain_transactions USING btree (blockchain_id, state, updated_at, id);

--
-- Name: idx_history_backfill_jobs_expired_lease; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_history_backfill_jobs_expired_lease ON public.history_backfill_jobs USING btree (lease_expires_at, id) WHERE ((status)::text = 'running'::text);

--
-- Name: idx_history_backfill_jobs_ready; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_history_backfill_jobs_ready ON public.history_backfill_jobs USING btree (blockchain_id, provider, stream, next_attempt_at, created_at, id) WHERE ((job_protocol = 1) AND ((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('retry'::character varying)::text])));

--
-- Name: idx_history_backfill_jobs_wallet; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_history_backfill_jobs_wallet ON public.history_backfill_jobs USING btree (wallet_id, created_at DESC);

--
-- Name: idx_history_job_assets_asset; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_history_job_assets_asset ON public.history_backfill_job_assets USING btree (blockchain_id, chain_asset_id, history_backfill_job_id);

--
-- Name: idx_project_chain_transaction_roles_listing; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_project_chain_transaction_roles_listing ON public.project_chain_transaction_roles USING btree (project_id, created_at DESC, chain_transaction_id DESC, role);

--
-- Name: idx_project_chain_transactions_listing; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_project_chain_transactions_listing ON public.project_chain_transactions USING btree (project_id, created_at DESC, chain_transaction_id DESC);

--
-- Name: idx_wallet_sync_cursors_blockchain; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_wallet_sync_cursors_blockchain ON public.wallet_sync_cursors USING btree (blockchain_id);

--
-- Name: uq_chain_blocks_canonical_position; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_chain_blocks_canonical_position ON public.chain_blocks USING btree (blockchain_id, "position") WHERE ((status)::text = ANY (ARRAY[('canonical'::character varying)::text, ('skipped'::character varying)::text]));

--
-- Name: uq_chain_blocks_hashed_identity; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_chain_blocks_hashed_identity ON public.chain_blocks USING btree (blockchain_id, "position", block_hash) WHERE (block_hash IS NOT NULL);

--
-- Name: uq_chain_blocks_skipped_identity; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_chain_blocks_skipped_identity ON public.chain_blocks USING btree (blockchain_id, "position") WHERE (block_hash IS NULL);

--
-- Name: uq_chain_effects_outbound_identity; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_chain_effects_outbound_identity ON public.chain_effects USING btree (id, blockchain_id, chain_asset_id);

--
-- Name: uq_chain_ingest_conflicts_open_event; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_chain_ingest_conflicts_open_event ON public.chain_ingest_conflicts USING btree (blockchain_id, event_key) WHERE ((status)::text = 'open'::text);

--
-- Name: uq_chain_sync_checkpoints_id_blockchain; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_chain_sync_checkpoints_id_blockchain ON public.chain_sync_checkpoints USING btree (id, blockchain_id);

--
-- Name: uq_transactions_dedup; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_transactions_dedup ON public.transactions USING btree (tx_id, token_id, to_address, amount);

--
-- Name: uq_wallet_sync_cursors_stream; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_wallet_sync_cursors_stream ON public.wallet_sync_cursors USING btree (provider, stream, blockchain_id, wallet_address, COALESCE(token_contract, ''::character varying));

COMMIT;
