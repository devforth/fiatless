BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 6 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- v1 baseline version 6 — external api idempotency webhooks.
--
-- Part of the compact baseline that replaced versions 1-112. The audited
-- pre-squash stream is tag legacy-migration-baseline-v0; this file is the
-- END STATE of the objects it owns, not a replay of how they got there.

--
-- Name: api_keys; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.api_keys (
    id uuid NOT NULL,
    project_id uuid NOT NULL,
    name character varying(255) NOT NULL,
    key_prefix character varying(32) NOT NULL,
    key_hash bytea NOT NULL,
    hash_algorithm character varying(32) NOT NULL,
    scopes jsonb NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    expires_at timestamp(6) with time zone,
    revoked_at timestamp(6) with time zone,
    revoked_by character varying(255),
    revocation_reason text,
    last_used_at timestamp(6) with time zone,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    rate_limit_per_minute integer DEFAULT 600 NOT NULL,
    CONSTRAINT api_keys_check CHECK ((updated_at >= created_at)),
    CONSTRAINT api_keys_hash_algorithm_check CHECK ((btrim((hash_algorithm)::text) <> ''::text)),
    CONSTRAINT api_keys_key_hash_check CHECK (((octet_length(key_hash) >= 32) AND (octet_length(key_hash) <= 512))),
    CONSTRAINT api_keys_key_prefix_check CHECK ((btrim((key_prefix)::text) <> ''::text)),
    CONSTRAINT api_keys_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT api_keys_name_check CHECK ((btrim((name)::text) <> ''::text)),
    CONSTRAINT api_keys_scopes_check CHECK (((jsonb_typeof(scopes) = 'array'::text) AND (jsonb_array_length(scopes) > 0))),
    CONSTRAINT ck_api_keys_expiry CHECK (((expires_at IS NULL) OR (expires_at > created_at))),
    CONSTRAINT ck_api_keys_last_used CHECK (((last_used_at IS NULL) OR (last_used_at >= created_at))),
    CONSTRAINT ck_api_keys_rate_limit CHECK ((rate_limit_per_minute > 0)),
    CONSTRAINT ck_api_keys_revocation CHECK ((((revoked_at IS NULL) AND (revoked_by IS NULL) AND (revocation_reason IS NULL)) OR ((revoked_at IS NOT NULL) AND (revoked_at >= created_at) AND (revoked_by IS NOT NULL) AND (btrim((revoked_by)::text) <> ''::text) AND (revocation_reason IS NOT NULL) AND (btrim(revocation_reason) <> ''::text))))
);


ALTER TABLE public.api_keys OWNER TO fiatless_schema_owner;

--
-- Name: api_rate_limit_counters; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.api_rate_limit_counters (
    subject_type character varying(16) NOT NULL,
    subject_id character varying(128) NOT NULL,
    window_start timestamp(6) with time zone NOT NULL,
    request_count bigint NOT NULL,
    CONSTRAINT api_rate_limit_counters_request_count_check CHECK ((request_count > 0)),
    CONSTRAINT api_rate_limit_counters_subject_id_check CHECK ((btrim((subject_id)::text) <> ''::text)),
    CONSTRAINT api_rate_limit_counters_subject_type_check CHECK (((subject_type)::text = ANY (ARRAY[('api_key'::character varying)::text, ('project'::character varying)::text])))
);


ALTER TABLE public.api_rate_limit_counters OWNER TO fiatless_schema_owner;

--
-- Name: idempotency_keys; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.idempotency_keys (
    id uuid NOT NULL,
    project_id uuid NOT NULL,
    api_key_id uuid,
    idempotency_key character varying(255) NOT NULL,
    operation character varying(255) NOT NULL,
    request_hash bytea NOT NULL,
    request_hash_algorithm character varying(32) DEFAULT 'sha256'::character varying NOT NULL,
    status character varying(16) NOT NULL,
    resource_type character varying(100),
    resource_id uuid,
    response_status integer,
    response_headers jsonb,
    response_body jsonb,
    completed_at timestamp(6) with time zone,
    expires_at timestamp(6) with time zone NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_idempotency_keys_resource CHECK ((((resource_type IS NULL) AND (resource_id IS NULL)) OR ((resource_type IS NOT NULL) AND (btrim((resource_type)::text) <> ''::text) AND (resource_id IS NOT NULL)))),
    CONSTRAINT ck_idempotency_keys_response_headers CHECK (((response_headers IS NULL) OR (jsonb_typeof(response_headers) = 'object'::text))),
    CONSTRAINT ck_idempotency_keys_state CHECK (((((status)::text = 'processing'::text) AND (completed_at IS NULL) AND (response_status IS NULL) AND (response_headers IS NULL) AND (response_body IS NULL)) OR (((status)::text = 'completed'::text) AND (completed_at IS NOT NULL) AND ((response_status >= 200) AND (response_status <= 399)) AND (response_headers IS NOT NULL) AND (response_body IS NOT NULL)) OR (((status)::text = 'failed'::text) AND (completed_at IS NOT NULL) AND ((response_status >= 400) AND (response_status <= 599)) AND (response_headers IS NOT NULL) AND (response_body IS NOT NULL)))),
    CONSTRAINT idempotency_keys_check CHECK (((completed_at IS NULL) OR (completed_at >= created_at))),
    CONSTRAINT idempotency_keys_check1 CHECK ((expires_at > created_at)),
    CONSTRAINT idempotency_keys_check2 CHECK ((updated_at >= created_at)),
    CONSTRAINT idempotency_keys_idempotency_key_check CHECK ((btrim((idempotency_key)::text) <> ''::text)),
    CONSTRAINT idempotency_keys_operation_check CHECK ((btrim((operation)::text) <> ''::text)),
    CONSTRAINT idempotency_keys_request_hash_algorithm_check CHECK ((btrim((request_hash_algorithm)::text) <> ''::text)),
    CONSTRAINT idempotency_keys_request_hash_check CHECK ((octet_length(request_hash) = 32)),
    CONSTRAINT idempotency_keys_status_check CHECK (((status)::text = ANY (ARRAY[('processing'::character varying)::text, ('completed'::character varying)::text, ('failed'::character varying)::text])))
);


ALTER TABLE public.idempotency_keys OWNER TO fiatless_schema_owner;

--
-- Name: webhook_deliveries; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.webhook_deliveries (
    id uuid NOT NULL,
    outbox_event_id uuid NOT NULL,
    webhook_endpoint_id uuid NOT NULL,
    project_id uuid NOT NULL,
    status character varying(16) DEFAULT 'pending'::character varying NOT NULL,
    attempt_count integer DEFAULT 0 NOT NULL,
    max_attempts integer DEFAULT 12 NOT NULL,
    next_attempt_at timestamp(6) with time zone,
    lease_owner character varying(255),
    lease_acquired_at timestamp(6) with time zone,
    lease_expires_at timestamp(6) with time zone,
    lease_fencing_token bigint DEFAULT 0 NOT NULL,
    last_attempt_at timestamp(6) with time zone,
    last_status_code integer,
    last_error_code character varying(100),
    delivered_at timestamp(6) with time zone,
    terminal_at timestamp(6) with time zone,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    replay_generation integer DEFAULT 0 NOT NULL,
    replayed_from_delivery_id uuid,
    replay_requested_by character varying(255),
    CONSTRAINT ck_webhook_deliveries_attempts CHECK ((attempt_count <= max_attempts)),
    CONSTRAINT ck_webhook_deliveries_lease CHECK (((((status)::text = 'delivering'::text) AND (lease_owner IS NOT NULL) AND (btrim((lease_owner)::text) <> ''::text) AND (lease_acquired_at IS NOT NULL) AND (lease_expires_at IS NOT NULL) AND (lease_expires_at > lease_acquired_at) AND (lease_fencing_token > 0) AND (attempt_count > 0)) OR (((status)::text <> 'delivering'::text) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)))),
    CONSTRAINT ck_webhook_deliveries_queue CHECK (((((status)::text = 'pending'::text) AND (next_attempt_at IS NOT NULL)) OR (((status)::text <> 'pending'::text) AND (((status)::text = 'delivering'::text) OR (next_attempt_at IS NULL))))),
    CONSTRAINT ck_webhook_deliveries_replay CHECK ((((replay_generation = 0) AND (replayed_from_delivery_id IS NULL) AND (replay_requested_by IS NULL)) OR ((replay_generation > 0) AND (replayed_from_delivery_id IS NOT NULL) AND (replay_requested_by IS NOT NULL) AND (btrim((replay_requested_by)::text) <> ''::text)))),
    CONSTRAINT ck_webhook_deliveries_result CHECK (((((status)::text = 'delivered'::text) AND (delivered_at IS NOT NULL) AND (terminal_at IS NOT NULL) AND (last_status_code IS NOT NULL)) OR (((status)::text = 'failed'::text) AND (delivered_at IS NULL) AND (terminal_at IS NOT NULL)) OR (((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('delivering'::character varying)::text])) AND (delivered_at IS NULL) AND (terminal_at IS NULL)))),
    CONSTRAINT ck_webhook_deliveries_updated CHECK ((updated_at >= created_at)),
    CONSTRAINT webhook_deliveries_attempt_count_check CHECK ((attempt_count >= 0)),
    CONSTRAINT webhook_deliveries_last_error_code_check CHECK (((last_error_code IS NULL) OR ((last_error_code)::text ~ '^[a-z][a-z0-9_]{0,99}$'::text))),
    CONSTRAINT webhook_deliveries_last_status_code_check CHECK (((last_status_code IS NULL) OR ((last_status_code >= 100) AND (last_status_code <= 599)))),
    CONSTRAINT webhook_deliveries_lease_fencing_token_check CHECK ((lease_fencing_token >= 0)),
    CONSTRAINT webhook_deliveries_max_attempts_check CHECK ((max_attempts > 0)),
    CONSTRAINT webhook_deliveries_replay_generation_check CHECK ((replay_generation >= 0)),
    CONSTRAINT webhook_deliveries_status_check CHECK (((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('delivering'::character varying)::text, ('delivered'::character varying)::text, ('failed'::character varying)::text])))
);


ALTER TABLE public.webhook_deliveries OWNER TO fiatless_schema_owner;

--
-- Name: webhook_endpoints; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.webhook_endpoints (
    id uuid NOT NULL,
    project_id uuid NOT NULL,
    url text NOT NULL,
    description character varying(255),
    secret_version integer DEFAULT 1 NOT NULL,
    status character varying(16) DEFAULT 'active'::character varying NOT NULL,
    disabled_reason_code character varying(100),
    created_by character varying(255) NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_webhook_endpoints_disabled CHECK (((((status)::text = 'active'::text) AND (disabled_reason_code IS NULL)) OR (((status)::text = 'disabled'::text) AND (disabled_reason_code IS NOT NULL) AND (btrim((disabled_reason_code)::text) <> ''::text)))),
    CONSTRAINT ck_webhook_endpoints_updated CHECK ((updated_at >= created_at)),
    CONSTRAINT webhook_endpoints_created_by_check CHECK ((btrim((created_by)::text) <> ''::text)),
    CONSTRAINT webhook_endpoints_description_check CHECK (((description IS NULL) OR (btrim((description)::text) <> ''::text))),
    CONSTRAINT webhook_endpoints_secret_version_check CHECK ((secret_version > 0)),
    CONSTRAINT webhook_endpoints_status_check CHECK (((status)::text = ANY (ARRAY[('active'::character varying)::text, ('disabled'::character varying)::text]))),
    CONSTRAINT webhook_endpoints_url_check CHECK (((url ~ '^https://[^[:space:]]+$'::text) AND ((length(url) >= 12) AND (length(url) <= 2048))))
);


ALTER TABLE public.webhook_endpoints OWNER TO fiatless_schema_owner;

--
-- Name: idx_api_keys_project_active; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_api_keys_project_active ON public.api_keys USING btree (project_id, expires_at, id) WHERE (revoked_at IS NULL);

--
-- Name: idx_idempotency_keys_expiry; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_idempotency_keys_expiry ON public.idempotency_keys USING btree (expires_at, id);

--
-- Name: idx_idempotency_keys_processing; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_idempotency_keys_processing ON public.idempotency_keys USING btree (created_at, id) WHERE ((status)::text = 'processing'::text);

--
-- Name: idx_webhook_deliveries_expired_lease; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_webhook_deliveries_expired_lease ON public.webhook_deliveries USING btree (lease_expires_at, id) WHERE ((status)::text = 'delivering'::text);

--
-- Name: idx_webhook_deliveries_project_page; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_webhook_deliveries_project_page ON public.webhook_deliveries USING btree (project_id, created_at DESC, id DESC);

--
-- Name: idx_webhook_deliveries_ready; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_webhook_deliveries_ready ON public.webhook_deliveries USING btree (next_attempt_at, created_at, id) WHERE ((status)::text = 'pending'::text);

--
-- Name: idx_webhook_endpoints_project_active; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_webhook_endpoints_project_active ON public.webhook_endpoints USING btree (project_id, id) WHERE ((status)::text = 'active'::text);

--
-- Name: uq_api_keys_key_hash; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_api_keys_key_hash ON public.api_keys USING btree (key_hash);

COMMIT;
