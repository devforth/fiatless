BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 7 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- v1 baseline version 7 — operator audit task health security.
--
-- Part of the compact baseline that replaced versions 1-112. The audited
-- pre-squash stream is tag legacy-migration-baseline-v0; this file is the
-- END STATE of the objects it owns, not a replay of how they got there.

--
-- Name: admin_users; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.admin_users (
    id uuid NOT NULL,
    email character varying(255) NOT NULL,
    password_hash character varying(255) NOT NULL,
    role character varying(255) NOT NULL,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_admin_users_role CHECK (((role)::text = ANY (ARRAY[('observer'::character varying)::text, ('operator'::character varying)::text, ('security_admin'::character varying)::text])))
);


ALTER TABLE public.admin_users OWNER TO fiatless_schema_owner;

--
-- Name: audit_events; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.audit_events (
    id uuid NOT NULL,
    project_id uuid,
    api_key_id uuid,
    actor_type character varying(32) NOT NULL,
    actor_id character varying(255) NOT NULL,
    action character varying(255) NOT NULL,
    target_type character varying(100) NOT NULL,
    target_id character varying(255) NOT NULL,
    request_id character varying(255),
    source_ip inet,
    user_agent text,
    before_state jsonb,
    after_state jsonb,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    occurred_at timestamp(6) with time zone NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT audit_events_action_check CHECK ((btrim((action)::text) <> ''::text)),
    CONSTRAINT audit_events_actor_id_check CHECK ((btrim((actor_id)::text) <> ''::text)),
    CONSTRAINT audit_events_actor_type_check CHECK (((actor_type)::text = ANY (ARRAY[('api_key'::character varying)::text, ('admin_user'::character varying)::text, ('system'::character varying)::text, ('worker'::character varying)::text]))),
    CONSTRAINT audit_events_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT audit_events_target_id_check CHECK ((btrim((target_id)::text) <> ''::text)),
    CONSTRAINT audit_events_target_type_check CHECK ((btrim((target_type)::text) <> ''::text)),
    CONSTRAINT ck_audit_events_actor_key CHECK (((((actor_type)::text = 'api_key'::text) AND (api_key_id IS NOT NULL) AND (project_id IS NOT NULL)) OR (((actor_type)::text <> 'api_key'::text) AND (api_key_id IS NULL)))),
    CONSTRAINT ck_audit_events_after CHECK (((after_state IS NULL) OR (jsonb_typeof(after_state) = 'object'::text))),
    CONSTRAINT ck_audit_events_before CHECK (((before_state IS NULL) OR (jsonb_typeof(before_state) = 'object'::text))),
    CONSTRAINT ck_audit_events_request_id CHECK (((request_id IS NULL) OR (btrim((request_id)::text) <> ''::text)))
);


ALTER TABLE public.audit_events OWNER TO fiatless_schema_owner;

--
-- Name: task_health; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.task_health (
    task_name character varying(255) NOT NULL,
    state character varying(16) NOT NULL,
    cycle_delay_seconds integer NOT NULL,
    timeout_seconds integer NOT NULL,
    runner_id character varying(255) NOT NULL,
    last_started_at timestamp(6) with time zone NOT NULL,
    last_success_at timestamp(6) with time zone,
    last_failure_at timestamp(6) with time zone,
    last_error text,
    consecutive_failures integer DEFAULT 0 NOT NULL,
    run_count bigint DEFAULT 1 NOT NULL,
    success_count bigint DEFAULT 0 NOT NULL,
    failure_count bigint DEFAULT 0 NOT NULL,
    created_at timestamp(6) with time zone NOT NULL,
    updated_at timestamp(6) with time zone NOT NULL,
    CONSTRAINT ck_task_health_clock CHECK (((updated_at >= created_at) AND (last_started_at >= created_at) AND ((last_success_at IS NULL) OR (last_success_at >= created_at)) AND ((last_failure_at IS NULL) OR (last_failure_at >= created_at)))),
    CONSTRAINT ck_task_health_consecutive CHECK ((consecutive_failures <= failure_count)),
    CONSTRAINT ck_task_health_counts CHECK (((success_count + failure_count) <= run_count)),
    CONSTRAINT ck_task_health_failure_evidence CHECK ((((last_failure_at IS NULL) AND (last_error IS NULL)) OR ((last_failure_at IS NOT NULL) AND (last_error IS NOT NULL) AND (btrim(last_error) <> ''::text)))),
    CONSTRAINT ck_task_health_state_evidence CHECK (((((state)::text <> 'succeeded'::text) OR (last_success_at IS NOT NULL)) AND (((state)::text <> 'failed'::text) OR (last_failure_at IS NOT NULL)))),
    CONSTRAINT task_health_consecutive_failures_check CHECK ((consecutive_failures >= 0)),
    CONSTRAINT task_health_cycle_delay_seconds_check CHECK ((cycle_delay_seconds > 0)),
    CONSTRAINT task_health_failure_count_check CHECK ((failure_count >= 0)),
    CONSTRAINT task_health_run_count_check CHECK ((run_count > 0)),
    CONSTRAINT task_health_runner_id_check CHECK ((btrim((runner_id)::text) <> ''::text)),
    CONSTRAINT task_health_state_check CHECK (((state)::text = ANY (ARRAY[('running'::character varying)::text, ('succeeded'::character varying)::text, ('failed'::character varying)::text]))),
    CONSTRAINT task_health_success_count_check CHECK ((success_count >= 0)),
    CONSTRAINT task_health_task_name_check CHECK ((btrim((task_name)::text) <> ''::text)),
    CONSTRAINT task_health_timeout_seconds_check CHECK ((timeout_seconds > 0))
);


ALTER TABLE public.task_health OWNER TO fiatless_schema_owner;

--
-- Name: idx_audit_events_project_time; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_audit_events_project_time ON public.audit_events USING btree (project_id, occurred_at DESC, id);

--
-- Name: idx_audit_events_request; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_audit_events_request ON public.audit_events USING btree (request_id) WHERE (request_id IS NOT NULL);

--
-- Name: idx_audit_events_target_time; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_audit_events_target_time ON public.audit_events USING btree (target_type, target_id, occurred_at DESC);

--
-- Name: idx_task_health_stale; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_task_health_stale ON public.task_health USING btree (updated_at);

COMMIT;
