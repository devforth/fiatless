BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 3 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- v1 baseline version 3 — ledger confirmations reorg outbox.
--
-- Part of the compact baseline that replaced versions 1-112. The audited
-- pre-squash stream is tag legacy-migration-baseline-v0; this file is the
-- END STATE of the objects it owns, not a replay of how they got there.

--
-- Name: outbound_canonical_reorg_account_fences; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.outbound_canonical_reorg_account_fences (
    case_id uuid NOT NULL,
    project_asset_account_id uuid CONSTRAINT outbound_canonical_reorg_acco_project_asset_account_id_not_null NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    purpose character varying(16) NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT outbound_canonical_reorg_account_fences_purpose_check CHECK (((purpose)::text = ANY (ARRAY[('principal'::character varying)::text, ('network_fee'::character varying)::text, ('account_rent'::character varying)::text])))
);


ALTER TABLE public.outbound_canonical_reorg_account_fences OWNER TO fiatless_schema_owner;

--
-- Name: outbound_canonical_reorg_cases; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.outbound_canonical_reorg_cases (
    id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    signed_transaction_intent_id uuid CONSTRAINT outbound_canonical_reorg_ca_signed_transaction_intent__not_null NOT NULL,
    evm_nonce_allocation_id uuid,
    generation bigint NOT NULL,
    status character varying(32) DEFAULT 'open'::character varying NOT NULL,
    tx_hash text NOT NULL,
    former_withdrawal_status character varying(16) CONSTRAINT outbound_canonical_reorg_case_former_withdrawal_status_not_null NOT NULL,
    former_transaction_state character varying(16) CONSTRAINT outbound_canonical_reorg_case_former_transaction_state_not_null NOT NULL,
    former_inclusion_block_id uuid CONSTRAINT outbound_canonical_reorg_cas_former_inclusion_block_id_not_null NOT NULL,
    former_inclusion_position bigint CONSTRAINT outbound_canonical_reorg_cas_former_inclusion_position_not_null NOT NULL,
    former_inclusion_block_hash text CONSTRAINT outbound_canonical_reorg_ca_former_inclusion_block_has_not_null NOT NULL,
    reason_code character varying(100) DEFAULT 'canonical_chain_reorg'::character varying NOT NULL,
    audit_event_id uuid,
    detected_at timestamp(6) with time zone NOT NULL,
    reappeared_at timestamp(6) with time zone,
    operator_attention_at timestamp(6) with time zone,
    resolved_at timestamp(6) with time zone,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_outbound_canonical_reorg_case_former_state CHECK (((((former_transaction_state)::text = 'detected'::text) AND ((former_withdrawal_status)::text = ANY (ARRAY[('broadcast'::character varying)::text, ('confirming'::character varying)::text]))) OR (((former_transaction_state)::text = 'confirming'::text) AND ((former_withdrawal_status)::text = ANY (ARRAY[('broadcast'::character varying)::text, ('confirming'::character varying)::text]))) OR (((former_transaction_state)::text = 'confirmed'::text) AND ((former_withdrawal_status)::text = ANY (ARRAY[('broadcast'::character varying)::text, ('confirming'::character varying)::text, ('confirmed'::character varying)::text, ('failed'::character varying)::text]))))),
    CONSTRAINT ck_outbound_canonical_reorg_case_lifecycle CHECK (((((status)::text = 'open'::text) AND (reappeared_at IS NULL) AND (operator_attention_at IS NULL) AND (resolved_at IS NULL)) OR (((status)::text = 'reappeared'::text) AND (reappeared_at IS NOT NULL) AND (operator_attention_at IS NULL) AND (resolved_at IS NULL)) OR (((status)::text = 'operator_attention'::text) AND (operator_attention_at IS NOT NULL) AND (resolved_at IS NULL)) OR (((status)::text = 'resolved'::text) AND (resolved_at IS NOT NULL) AND (reappeared_at IS NOT NULL) AND (operator_attention_at IS NULL)))),
    CONSTRAINT outbound_canonical_reorg_case_former_inclusion_block_hash_check CHECK ((btrim(former_inclusion_block_hash) <> ''::text)),
    CONSTRAINT outbound_canonical_reorg_cases_check CHECK ((detected_at >= (created_at - '00:10:00'::interval))),
    CONSTRAINT outbound_canonical_reorg_cases_check1 CHECK (((reappeared_at IS NULL) OR (reappeared_at >= detected_at))),
    CONSTRAINT outbound_canonical_reorg_cases_check2 CHECK (((operator_attention_at IS NULL) OR (operator_attention_at >= detected_at))),
    CONSTRAINT outbound_canonical_reorg_cases_check3 CHECK (((resolved_at IS NULL) OR (resolved_at >= detected_at))),
    CONSTRAINT outbound_canonical_reorg_cases_check4 CHECK (((resolved_at IS NULL) OR (reappeared_at IS NULL) OR (resolved_at >= reappeared_at))),
    CONSTRAINT outbound_canonical_reorg_cases_check5 CHECK ((updated_at >= created_at)),
    CONSTRAINT outbound_canonical_reorg_cases_former_inclusion_position_check CHECK ((former_inclusion_position >= 0)),
    CONSTRAINT outbound_canonical_reorg_cases_former_transaction_state_check CHECK (((former_transaction_state)::text = ANY (ARRAY[('detected'::character varying)::text, ('confirming'::character varying)::text, ('confirmed'::character varying)::text]))),
    CONSTRAINT outbound_canonical_reorg_cases_former_withdrawal_status_check CHECK (((former_withdrawal_status)::text = ANY (ARRAY[('broadcast'::character varying)::text, ('confirming'::character varying)::text, ('confirmed'::character varying)::text, ('failed'::character varying)::text]))),
    CONSTRAINT outbound_canonical_reorg_cases_generation_check CHECK ((generation > 0)),
    CONSTRAINT outbound_canonical_reorg_cases_reason_code_check CHECK (((reason_code)::text = 'canonical_chain_reorg'::text)),
    CONSTRAINT outbound_canonical_reorg_cases_status_check CHECK (((status)::text = ANY (ARRAY[('open'::character varying)::text, ('reappeared'::character varying)::text, ('operator_attention'::character varying)::text, ('resolved'::character varying)::text]))),
    CONSTRAINT outbound_canonical_reorg_cases_tx_hash_check CHECK (((tx_hash ~ '^0x[0-9a-f]{64}$'::text) OR (tx_hash ~ '^0x[0-9a-f]{128}$'::text)))
);


ALTER TABLE public.outbound_canonical_reorg_cases OWNER TO fiatless_schema_owner;

--
-- Name: outbound_canonical_reorg_posting_links; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.outbound_canonical_reorg_posting_links (
    case_id uuid NOT NULL,
    posting_id uuid NOT NULL,
    role character varying(32) NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT outbound_canonical_reorg_posting_links_role_check CHECK (((role)::text = ANY (ARRAY[('orphan_reversal'::character varying)::text, ('reappearance_redebit'::character varying)::text])))
);


ALTER TABLE public.outbound_canonical_reorg_posting_links OWNER TO fiatless_schema_owner;

--
-- Name: outbox_events; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.outbox_events (
    id uuid NOT NULL,
    project_id uuid,
    deduplication_key character varying(512) NOT NULL,
    event_type character varying(255) NOT NULL,
    aggregate_type character varying(100) NOT NULL,
    aggregate_id character varying(255) NOT NULL,
    schema_version integer DEFAULT 1 NOT NULL,
    payload jsonb NOT NULL,
    occurred_at timestamp(6) with time zone NOT NULL,
    available_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    lease_owner character varying(255),
    lease_acquired_at timestamp(6) with time zone,
    lease_expires_at timestamp(6) with time zone,
    published_at timestamp(6) with time zone,
    attempt_count integer DEFAULT 0 NOT NULL,
    last_attempt_at timestamp(6) with time zone,
    last_error text,
    last_error_at timestamp(6) with time zone,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_outbox_events_error CHECK ((((last_error IS NULL) AND (last_error_at IS NULL)) OR ((last_error IS NOT NULL) AND (btrim(last_error) <> ''::text) AND (last_error_at IS NOT NULL)))),
    CONSTRAINT ck_outbox_events_lease CHECK ((((lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)) OR ((lease_owner IS NOT NULL) AND (btrim((lease_owner)::text) <> ''::text) AND (lease_acquired_at IS NOT NULL) AND (lease_expires_at IS NOT NULL) AND (lease_expires_at > lease_acquired_at)))),
    CONSTRAINT ck_outbox_events_published CHECK (((published_at IS NULL) OR ((published_at >= created_at) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)))),
    CONSTRAINT outbox_events_aggregate_id_check CHECK ((btrim((aggregate_id)::text) <> ''::text)),
    CONSTRAINT outbox_events_aggregate_type_check CHECK ((btrim((aggregate_type)::text) <> ''::text)),
    CONSTRAINT outbox_events_attempt_count_check CHECK ((attempt_count >= 0)),
    CONSTRAINT outbox_events_check CHECK (((last_attempt_at IS NULL) OR (last_attempt_at >= created_at))),
    CONSTRAINT outbox_events_check1 CHECK (((last_error_at IS NULL) OR (last_error_at >= created_at))),
    CONSTRAINT outbox_events_deduplication_key_check CHECK ((btrim((deduplication_key)::text) <> ''::text)),
    CONSTRAINT outbox_events_event_type_check CHECK ((btrim((event_type)::text) <> ''::text)),
    CONSTRAINT outbox_events_payload_check CHECK ((jsonb_typeof(payload) = 'object'::text)),
    CONSTRAINT outbox_events_schema_version_check CHECK ((schema_version > 0))
);


ALTER TABLE public.outbox_events OWNER TO fiatless_schema_owner;

--
-- Name: project_asset_accounts; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.project_asset_accounts (
    id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    status character varying(16) DEFAULT 'active'::character varying NOT NULL,
    lock_version bigint DEFAULT 0 NOT NULL,
    status_reason_code character varying(100),
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_project_asset_accounts_reason CHECK (((((status)::text = 'active'::text) AND (status_reason_code IS NULL)) OR (((status)::text <> 'active'::text) AND (status_reason_code IS NOT NULL) AND (btrim((status_reason_code)::text) <> ''::text)))),
    CONSTRAINT project_asset_accounts_check CHECK ((updated_at >= created_at)),
    CONSTRAINT project_asset_accounts_lock_version_check CHECK ((lock_version >= 0)),
    CONSTRAINT project_asset_accounts_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT project_asset_accounts_status_check CHECK (((status)::text = ANY (ARRAY[('active'::character varying)::text, ('frozen'::character varying)::text, ('closed'::character varying)::text])))
);


ALTER TABLE public.project_asset_accounts OWNER TO fiatless_schema_owner;

--
-- Name: project_asset_postings; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.project_asset_postings (
    id uuid NOT NULL,
    project_asset_account_id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    direction character varying(8) NOT NULL,
    amount numeric NOT NULL,
    raw_amount text NOT NULL,
    role character varying(32) NOT NULL,
    source_type character varying(32) NOT NULL,
    chain_effect_id uuid,
    withdrawal_id uuid,
    audit_event_id uuid,
    reverses_posting_id uuid,
    description text,
    created_by character varying(255) NOT NULL,
    effective_at timestamp(6) with time zone NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_project_asset_postings_source CHECK (((((source_type)::text = 'chain_effect'::text) AND (chain_effect_id IS NOT NULL) AND (withdrawal_id IS NULL) AND (audit_event_id IS NULL) AND (reverses_posting_id IS NULL) AND ((role)::text = ANY (ARRAY[('chain_effect'::character varying)::text, ('network_fee'::character varying)::text, ('rent'::character varying)::text, ('issuer_fee'::character varying)::text]))) OR (((source_type)::text = 'withdrawal_settlement'::text) AND (chain_effect_id IS NULL) AND (withdrawal_id IS NOT NULL) AND (audit_event_id IS NULL) AND (reverses_posting_id IS NULL) AND ((role)::text = ANY (ARRAY[('principal'::character varying)::text, ('network_fee'::character varying)::text, ('rent'::character varying)::text]))) OR (((source_type)::text = 'operator_adjustment'::text) AND (chain_effect_id IS NULL) AND (withdrawal_id IS NULL) AND (audit_event_id IS NOT NULL) AND (reverses_posting_id IS NULL) AND ((role)::text = 'adjustment'::text)) OR (((source_type)::text = 'reversal'::text) AND (chain_effect_id IS NULL) AND (withdrawal_id IS NULL) AND (audit_event_id IS NOT NULL) AND (reverses_posting_id IS NOT NULL) AND ((role)::text = 'reversal'::text)))),
    CONSTRAINT project_asset_postings_amount_check CHECK (((amount > (0)::numeric) AND ((amount)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])))),
    CONSTRAINT project_asset_postings_check CHECK (((btrim(raw_amount) <> ''::text) AND (raw_amount = (amount)::text))),
    CONSTRAINT project_asset_postings_created_by_check CHECK ((btrim((created_by)::text) <> ''::text)),
    CONSTRAINT project_asset_postings_description_check CHECK (((description IS NULL) OR (btrim(description) <> ''::text))),
    CONSTRAINT project_asset_postings_direction_check CHECK (((direction)::text = ANY (ARRAY[('credit'::character varying)::text, ('debit'::character varying)::text]))),
    CONSTRAINT project_asset_postings_role_check CHECK (((role)::text = ANY (ARRAY[('chain_effect'::character varying)::text, ('principal'::character varying)::text, ('network_fee'::character varying)::text, ('rent'::character varying)::text, ('issuer_fee'::character varying)::text, ('adjustment'::character varying)::text, ('reversal'::character varying)::text]))),
    CONSTRAINT project_asset_postings_source_type_check CHECK (((source_type)::text = ANY (ARRAY[('chain_effect'::character varying)::text, ('withdrawal_settlement'::character varying)::text, ('operator_adjustment'::character varying)::text, ('reversal'::character varying)::text])))
);


ALTER TABLE public.project_asset_postings OWNER TO fiatless_schema_owner;

--
-- Name: idx_outbound_canonical_reorg_account_fences_owner; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_outbound_canonical_reorg_account_fences_owner ON public.outbound_canonical_reorg_account_fences USING btree (project_asset_account_id, case_id, purpose);

--
-- Name: idx_outbound_canonical_reorg_cases_open; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_outbound_canonical_reorg_cases_open ON public.outbound_canonical_reorg_cases USING btree (status, detected_at, id) WHERE ((status)::text <> 'resolved'::text);

--
-- Name: idx_outbound_canonical_reorg_cases_transaction; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_outbound_canonical_reorg_cases_transaction ON public.outbound_canonical_reorg_cases USING btree (chain_transaction_id, generation);

--
-- Name: idx_outbound_canonical_reorg_posting_links_case; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_outbound_canonical_reorg_posting_links_case ON public.outbound_canonical_reorg_posting_links USING btree (case_id, role, created_at, posting_id);

--
-- Name: idx_outbox_events_aggregate; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_outbox_events_aggregate ON public.outbox_events USING btree (aggregate_type, aggregate_id, occurred_at DESC);

--
-- Name: idx_outbox_events_expired_lease; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_outbox_events_expired_lease ON public.outbox_events USING btree (lease_expires_at, id) WHERE ((published_at IS NULL) AND (lease_expires_at IS NOT NULL));

--
-- Name: idx_outbox_events_ready; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_outbox_events_ready ON public.outbox_events USING btree (available_at, created_at, id) INCLUDE (lease_expires_at, attempt_count) WHERE (published_at IS NULL);

--
-- Name: idx_project_asset_accounts_project; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_project_asset_accounts_project ON public.project_asset_accounts USING btree (project_id, status, blockchain_id, chain_asset_id);

--
-- Name: idx_project_asset_postings_balance; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_project_asset_postings_balance ON public.project_asset_postings USING btree (project_asset_account_id, created_at, id);

--
-- Name: uq_outbound_canonical_reorg_case_current; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_outbound_canonical_reorg_case_current ON public.outbound_canonical_reorg_cases USING btree (withdrawal_id) WHERE ((status)::text <> 'resolved'::text);

--
-- Name: uq_project_asset_postings_adjustment; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_project_asset_postings_adjustment ON public.project_asset_postings USING btree (project_asset_account_id, audit_event_id) WHERE ((source_type)::text = 'operator_adjustment'::text);

--
-- Name: uq_project_asset_postings_effect; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_project_asset_postings_effect ON public.project_asset_postings USING btree (chain_effect_id) WHERE (chain_effect_id IS NOT NULL);

--
-- Name: uq_project_asset_postings_reversal; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_project_asset_postings_reversal ON public.project_asset_postings USING btree (reverses_posting_id) WHERE (reverses_posting_id IS NOT NULL);

--
-- Name: uq_project_asset_postings_withdrawal; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_project_asset_postings_withdrawal ON public.project_asset_postings USING btree (withdrawal_id, role) WHERE (withdrawal_id IS NOT NULL);

COMMIT;
