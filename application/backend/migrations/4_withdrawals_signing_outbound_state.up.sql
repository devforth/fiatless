BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 4 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- v1 baseline version 4 — withdrawals signing outbound state.
--
-- Part of the compact baseline that replaced versions 1-112. The audited
-- pre-squash stream is tag legacy-migration-baseline-v0; this file is the
-- END STATE of the objects it owns, not a replay of how they got there.

--
-- Name: evm_nonce_allocations; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_nonce_allocations (
    id uuid NOT NULL,
    nonce_state_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    address text NOT NULL,
    withdrawal_id uuid NOT NULL,
    generation bigint DEFAULT 1 NOT NULL,
    nonce numeric NOT NULL,
    allocation_fencing_token bigint NOT NULL,
    withdrawal_fencing_token bigint NOT NULL,
    allocated_by character varying(255) NOT NULL,
    status character varying(32) DEFAULT 'allocated'::character varying NOT NULL,
    signed_at timestamp(6) with time zone,
    broadcast_at timestamp(6) with time zone,
    terminal_at timestamp(6) with time zone,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_evm_nonce_allocations_lifecycle CHECK (((((status)::text = 'allocated'::text) AND (signed_at IS NULL) AND (broadcast_at IS NULL) AND (terminal_at IS NULL)) OR (((status)::text = 'signed'::text) AND (signed_at IS NOT NULL) AND (broadcast_at IS NULL) AND (terminal_at IS NULL)) OR (((status)::text = ANY (ARRAY[('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text])) AND (signed_at IS NOT NULL) AND (terminal_at IS NULL)) OR (((status)::text = ANY (ARRAY[('confirmed'::character varying)::text, ('replaced'::character varying)::text])) AND (signed_at IS NOT NULL) AND (broadcast_at IS NOT NULL) AND (terminal_at IS NOT NULL)))),
    CONSTRAINT ck_evm_nonce_allocations_nonce CHECK (((nonce >= (0)::numeric) AND (trunc(nonce) = nonce) AND (nonce <= '18446744073709551615'::numeric))),
    CONSTRAINT evm_nonce_allocations_allocated_by_check CHECK ((btrim((allocated_by)::text) <> ''::text)),
    CONSTRAINT evm_nonce_allocations_allocation_fencing_token_check CHECK ((allocation_fencing_token > 0)),
    CONSTRAINT evm_nonce_allocations_check CHECK (((signed_at IS NULL) OR (signed_at >= created_at))),
    CONSTRAINT evm_nonce_allocations_check1 CHECK (((broadcast_at IS NULL) OR (broadcast_at >= signed_at))),
    CONSTRAINT evm_nonce_allocations_check2 CHECK (((terminal_at IS NULL) OR (terminal_at >= COALESCE(broadcast_at, signed_at, created_at)))),
    CONSTRAINT evm_nonce_allocations_check3 CHECK ((updated_at >= created_at)),
    CONSTRAINT evm_nonce_allocations_generation_check CHECK ((generation > 0)),
    CONSTRAINT evm_nonce_allocations_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT evm_nonce_allocations_status_check CHECK (((status)::text = ANY (ARRAY[('allocated'::character varying)::text, ('signed'::character varying)::text, ('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text, ('confirmed'::character varying)::text, ('replaced'::character varying)::text]))),
    CONSTRAINT evm_nonce_allocations_withdrawal_fencing_token_check CHECK ((withdrawal_fencing_token > 0))
);


ALTER TABLE public.evm_nonce_allocations OWNER TO fiatless_schema_owner;

--
-- Name: withdrawals; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.withdrawals (
    id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    allowlist_revision bigint NOT NULL,
    source character varying(16) NOT NULL,
    amount numeric NOT NULL,
    raw_amount text NOT NULL,
    destination_type character varying(32) NOT NULL,
    destination_address text NOT NULL,
    destination_tag bigint,
    destination_memo text,
    fee_policy character varying(16) NOT NULL,
    status character varying(16) DEFAULT 'queued'::character varying NOT NULL,
    chain_transaction_id uuid,
    tx_hash text,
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
    requested_by character varying(255) NOT NULL,
    broadcast_at timestamp(6) with time zone,
    completed_at timestamp(6) with time zone,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    lease_fencing_token bigint DEFAULT 0 NOT NULL,
    CONSTRAINT ck_withdrawals_attempts CHECK ((attempt_count <= max_attempts)),
    CONSTRAINT ck_withdrawals_broadcast CHECK (((((status)::text = ANY (ARRAY[('broadcast'::character varying)::text, ('confirming'::character varying)::text, ('confirmed'::character varying)::text])) AND (tx_hash IS NOT NULL) AND (btrim(tx_hash) <> ''::text) AND (broadcast_at IS NOT NULL)) OR ((status)::text <> ALL (ARRAY[('broadcast'::character varying)::text, ('confirming'::character varying)::text, ('confirmed'::character varying)::text])))),
    CONSTRAINT ck_withdrawals_confirmation_link CHECK (((((status)::text = ANY (ARRAY[('confirming'::character varying)::text, ('confirmed'::character varying)::text])) AND (chain_transaction_id IS NOT NULL)) OR ((status)::text <> ALL (ARRAY[('confirming'::character varying)::text, ('confirmed'::character varying)::text])))),
    CONSTRAINT ck_withdrawals_error CHECK ((((last_error IS NULL) AND (last_error_at IS NULL)) OR ((last_error IS NOT NULL) AND (btrim(last_error) <> ''::text) AND (last_error_at IS NOT NULL)))),
    CONSTRAINT ck_withdrawals_lease CHECK (((((status)::text = 'signing'::text) AND (lease_owner IS NOT NULL) AND (btrim((lease_owner)::text) <> ''::text) AND (lease_acquired_at IS NOT NULL) AND (lease_expires_at IS NOT NULL) AND (lease_expires_at > lease_acquired_at)) OR (((status)::text <> 'signing'::text) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)))),
    CONSTRAINT ck_withdrawals_lease_fencing_token CHECK (((lease_fencing_token >= 0) AND (((status)::text <> 'signing'::text) OR (lease_fencing_token > 0)))),
    CONSTRAINT ck_withdrawals_prebroadcast CHECK ((((status)::text <> ALL (ARRAY[('queued'::character varying)::text, ('signing'::character varying)::text, ('cancelled'::character varying)::text])) OR ((chain_transaction_id IS NULL) AND (tx_hash IS NULL) AND (broadcast_at IS NULL)))),
    CONSTRAINT ck_withdrawals_public_failure CHECK (((((status)::text = 'failed'::text) AND (failure_code IS NOT NULL) AND (btrim((failure_code)::text) <> ''::text) AND (failure_message IS NOT NULL) AND (btrim(failure_message) <> ''::text) AND (failure_retryable IS NOT NULL)) OR (((status)::text <> 'failed'::text) AND (failure_code IS NULL) AND (failure_message IS NULL) AND (failure_retryable IS NULL)))),
    CONSTRAINT ck_withdrawals_queue CHECK (((((status)::text = 'queued'::text) AND (next_attempt_at IS NOT NULL)) OR (((status)::text <> 'queued'::text) AND (next_attempt_at IS NULL)))),
    CONSTRAINT ck_withdrawals_terminal CHECK (((((status)::text = ANY (ARRAY[('confirmed'::character varying)::text, ('failed'::character varying)::text, ('cancelled'::character varying)::text])) AND (completed_at IS NOT NULL)) OR (((status)::text <> ALL (ARRAY[('confirmed'::character varying)::text, ('failed'::character varying)::text, ('cancelled'::character varying)::text])) AND (completed_at IS NULL)))),
    CONSTRAINT withdrawals_allowlist_revision_check CHECK ((allowlist_revision > 0)),
    CONSTRAINT withdrawals_amount_check CHECK (((amount > (0)::numeric) AND ((amount)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])))),
    CONSTRAINT withdrawals_attempt_count_check CHECK ((attempt_count >= 0)),
    CONSTRAINT withdrawals_check CHECK (((btrim(raw_amount) <> ''::text) AND (raw_amount = (amount)::text))),
    CONSTRAINT withdrawals_check1 CHECK (((last_attempt_at IS NULL) OR (last_attempt_at >= created_at))),
    CONSTRAINT withdrawals_check2 CHECK (((last_error_at IS NULL) OR (last_error_at >= created_at))),
    CONSTRAINT withdrawals_check3 CHECK (((broadcast_at IS NULL) OR (broadcast_at >= created_at))),
    CONSTRAINT withdrawals_check4 CHECK (((completed_at IS NULL) OR (completed_at >= created_at))),
    CONSTRAINT withdrawals_check5 CHECK ((updated_at >= created_at)),
    CONSTRAINT withdrawals_destination_address_check CHECK ((btrim(destination_address) <> ''::text)),
    CONSTRAINT withdrawals_destination_memo_check CHECK (((destination_memo IS NULL) OR (btrim(destination_memo) <> ''::text))),
    CONSTRAINT withdrawals_destination_tag_check CHECK (((destination_tag >= 0) AND (destination_tag <= '4294967295'::bigint))),
    CONSTRAINT withdrawals_destination_type_check CHECK (((destination_type)::text = ANY (ARRAY[('address'::character varying)::text, ('wallet_owner'::character varying)::text]))),
    CONSTRAINT withdrawals_fee_policy_check CHECK (((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text]))),
    CONSTRAINT withdrawals_max_attempts_check CHECK ((max_attempts > 0)),
    CONSTRAINT withdrawals_requested_by_check CHECK ((btrim((requested_by)::text) <> ''::text)),
    CONSTRAINT withdrawals_source_check CHECK (((source)::text = 'treasury'::text)),
    CONSTRAINT withdrawals_status_check CHECK (((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('signing'::character varying)::text, ('broadcast'::character varying)::text, ('confirming'::character varying)::text, ('confirmed'::character varying)::text, ('failed'::character varying)::text, ('cancelled'::character varying)::text])))
);


ALTER TABLE public.withdrawals OWNER TO fiatless_schema_owner;

--
-- Name: withdrawal_reservations; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.withdrawal_reservations (
    id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    project_asset_account_id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    purpose character varying(16) NOT NULL,
    generation bigint DEFAULT 1 NOT NULL,
    amount numeric NOT NULL,
    raw_amount text NOT NULL,
    status character varying(16) DEFAULT 'active'::character varying NOT NULL,
    withdrawal_fencing_token bigint NOT NULL,
    reservation_token uuid NOT NULL,
    reserved_by character varying(255) NOT NULL,
    settlement_posting_id uuid,
    release_reason_code character varying(100),
    released_by character varying(255),
    terminal_at timestamp(6) with time zone,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_withdrawal_reservations_result CHECK (((((status)::text = 'active'::text) AND (settlement_posting_id IS NULL) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NULL)) OR (((status)::text = 'consumed'::text) AND (settlement_posting_id IS NOT NULL) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NOT NULL)) OR (((status)::text = 'released'::text) AND (settlement_posting_id IS NULL) AND (release_reason_code IS NOT NULL) AND (btrim((release_reason_code)::text) <> ''::text) AND (released_by IS NOT NULL) AND (btrim((released_by)::text) <> ''::text) AND (terminal_at IS NOT NULL)))),
    CONSTRAINT withdrawal_reservations_amount_check CHECK (((amount > (0)::numeric) AND ((amount)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])))),
    CONSTRAINT withdrawal_reservations_check CHECK (((btrim(raw_amount) <> ''::text) AND (raw_amount = (amount)::text))),
    CONSTRAINT withdrawal_reservations_check1 CHECK (((terminal_at IS NULL) OR (terminal_at >= created_at))),
    CONSTRAINT withdrawal_reservations_check2 CHECK ((updated_at >= created_at)),
    CONSTRAINT withdrawal_reservations_generation_check CHECK ((generation > 0)),
    CONSTRAINT withdrawal_reservations_purpose_check CHECK (((purpose)::text = ANY (ARRAY[('principal'::character varying)::text, ('network_fee'::character varying)::text, ('account_rent'::character varying)::text]))),
    CONSTRAINT withdrawal_reservations_reserved_by_check CHECK ((btrim((reserved_by)::text) <> ''::text)),
    CONSTRAINT withdrawal_reservations_status_check CHECK (((status)::text = ANY (ARRAY[('active'::character varying)::text, ('consumed'::character varying)::text, ('released'::character varying)::text]))),
    CONSTRAINT withdrawal_reservations_withdrawal_fencing_token_check CHECK ((withdrawal_fencing_token > 0))
);


ALTER TABLE public.withdrawal_reservations OWNER TO fiatless_schema_owner;

--
-- Name: bitcoin_transaction_intents; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.bitcoin_transaction_intents (
    signed_transaction_intent_id uuid CONSTRAINT bitcoin_transaction_intents_signed_transaction_intent__not_null NOT NULL,
    withdrawal_id uuid NOT NULL,
    project_id uuid NOT NULL,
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
    lock_time bigint DEFAULT 0 NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT bitcoin_transaction_intents_change_script_check CHECK (((change_script IS NULL) OR (octet_length(change_script) > 0))),
    CONSTRAINT bitcoin_transaction_intents_estimated_vsize_check CHECK (((estimated_vsize > 0) AND (estimated_vsize <= 100000))),
    CONSTRAINT bitcoin_transaction_intents_fee_rate_sat_per_vbyte_check CHECK (((fee_rate_sat_per_vbyte > 0) AND (fee_rate_sat_per_vbyte <= 100000))),
    CONSTRAINT bitcoin_transaction_intents_input_count_check CHECK ((input_count > 0)),
    CONSTRAINT bitcoin_transaction_intents_lock_time_check CHECK (((lock_time >= 0) AND (lock_time <= '4294967295'::bigint))),
    CONSTRAINT bitcoin_transaction_intents_recipient_script_check CHECK ((octet_length(recipient_script) > 0)),
    CONSTRAINT bitcoin_transaction_intents_txid_check CHECK ((txid ~ '^0x[0-9a-f]{64}$'::text)),
    CONSTRAINT ck_bitcoin_transaction_intents_amounts CHECK (((recipient_sat > 0) AND (change_sat >= 0) AND (fee_sat > 0) AND (input_total_sat > 0) AND (input_total_sat <= '2100000000000000'::bigint))),
    CONSTRAINT ck_bitcoin_transaction_intents_balance CHECK ((input_total_sat = ((recipient_sat + change_sat) + fee_sat))),
    CONSTRAINT ck_bitcoin_transaction_intents_change_pairing CHECK ((((change_sat = 0) AND (change_script IS NULL)) OR ((change_sat > 0) AND (change_script IS NOT NULL)))),
    CONSTRAINT ck_bitcoin_transaction_intents_relay_floor CHECK ((fee_sat >= estimated_vsize))
);


ALTER TABLE public.bitcoin_transaction_intents OWNER TO fiatless_schema_owner;

--
-- Name: evm_account_nonce_states; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_account_nonce_states (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    address text NOT NULL,
    next_nonce numeric NOT NULL,
    observed_pending_nonce numeric NOT NULL,
    observed_at timestamp(6) with time zone NOT NULL,
    observed_block_position bigint,
    version bigint DEFAULT 0 NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_evm_account_nonce_states_address CHECK ((((address ~ '^0x[0-9a-f]{40}$'::text) OR (address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (address <> '0x0000000000000000000000000000000000000000'::text) AND (address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (address <> '11111111111111111111111111111111'::text) AND (address <> '1nc1nerator11111111111111111111111111111111'::text) AND (address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT ck_evm_account_nonce_states_next CHECK (((next_nonce >= (0)::numeric) AND (trunc(next_nonce) = next_nonce) AND (next_nonce <= '18446744073709551615'::numeric))),
    CONSTRAINT ck_evm_account_nonce_states_observed CHECK (((observed_pending_nonce >= (0)::numeric) AND (trunc(observed_pending_nonce) = observed_pending_nonce) AND (observed_pending_nonce <= '18446744073709551615'::numeric) AND (next_nonce >= observed_pending_nonce))),
    CONSTRAINT evm_account_nonce_states_check CHECK ((updated_at >= created_at)),
    CONSTRAINT evm_account_nonce_states_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT evm_account_nonce_states_observed_block_position_check CHECK ((observed_block_position >= 0)),
    CONSTRAINT evm_account_nonce_states_version_check CHECK ((version >= 0))
);


ALTER TABLE public.evm_account_nonce_states OWNER TO fiatless_schema_owner;

--
-- Name: outbound_broadcast_attempts; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.outbound_broadcast_attempts (
    id uuid NOT NULL,
    signed_transaction_intent_id uuid CONSTRAINT outbound_broadcast_attempts_signed_transaction_intent__not_null NOT NULL,
    withdrawal_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    attempt_number integer NOT NULL,
    attempt_token uuid NOT NULL,
    withdrawal_fencing_token bigint NOT NULL,
    provider character varying(100) NOT NULL,
    worker_id character varying(255) NOT NULL,
    status character varying(16) DEFAULT 'started'::character varying NOT NULL,
    provider_reference text,
    safe_error_code character varying(100),
    safe_context jsonb DEFAULT '{}'::jsonb NOT NULL,
    started_at timestamp(6) with time zone NOT NULL,
    completed_at timestamp(6) with time zone,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    reconciliation_case_id uuid,
    reconciliation_fencing_token bigint,
    CONSTRAINT ck_outbound_broadcast_attempt_result CHECK (((((status)::text = 'started'::text) AND (completed_at IS NULL) AND (provider_reference IS NULL) AND (safe_error_code IS NULL)) OR (((status)::text = 'accepted'::text) AND (completed_at IS NOT NULL) AND (provider_reference IS NOT NULL) AND (btrim(provider_reference) <> ''::text) AND (safe_error_code IS NULL)) OR (((status)::text = ANY (ARRAY[('rejected'::character varying)::text, ('ambiguous'::character varying)::text])) AND (completed_at IS NOT NULL) AND (safe_error_code IS NOT NULL) AND (btrim((safe_error_code)::text) <> ''::text)))),
    CONSTRAINT ck_outbound_broadcast_attempts_reconciliation_owner CHECK ((((reconciliation_case_id IS NULL) AND (reconciliation_fencing_token IS NULL)) OR ((reconciliation_case_id IS NOT NULL) AND (reconciliation_fencing_token IS NOT NULL) AND (reconciliation_fencing_token > 0)))),
    CONSTRAINT outbound_broadcast_attempts_attempt_number_check CHECK ((attempt_number > 0)),
    CONSTRAINT outbound_broadcast_attempts_check CHECK ((started_at >= (created_at - '00:10:00'::interval))),
    CONSTRAINT outbound_broadcast_attempts_check1 CHECK (((completed_at IS NULL) OR (completed_at >= started_at))),
    CONSTRAINT outbound_broadcast_attempts_check2 CHECK ((updated_at >= created_at)),
    CONSTRAINT outbound_broadcast_attempts_provider_check CHECK ((btrim((provider)::text) <> ''::text)),
    CONSTRAINT outbound_broadcast_attempts_safe_context_check CHECK ((jsonb_typeof(safe_context) = 'object'::text)),
    CONSTRAINT outbound_broadcast_attempts_status_check CHECK (((status)::text = ANY (ARRAY[('started'::character varying)::text, ('accepted'::character varying)::text, ('rejected'::character varying)::text, ('ambiguous'::character varying)::text]))),
    CONSTRAINT outbound_broadcast_attempts_withdrawal_fencing_token_check CHECK ((withdrawal_fencing_token > 0)),
    CONSTRAINT outbound_broadcast_attempts_worker_id_check CHECK ((btrim((worker_id)::text) <> ''::text))
);


ALTER TABLE public.outbound_broadcast_attempts OWNER TO fiatless_schema_owner;

--
-- Name: outbound_reconciliation_cases; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.outbound_reconciliation_cases (
    id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    signed_transaction_intent_id uuid CONSTRAINT outbound_reconciliation_cas_signed_transaction_intent__not_null NOT NULL,
    broadcast_attempt_id uuid,
    generation bigint DEFAULT 1 NOT NULL,
    reason_code character varying(100) NOT NULL,
    status character varying(32) DEFAULT 'pending'::character varying NOT NULL,
    attempt_count integer DEFAULT 0 NOT NULL,
    max_attempts integer DEFAULT 20 NOT NULL,
    next_attempt_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP,
    last_attempt_at timestamp(6) with time zone,
    lease_owner character varying(255),
    lease_acquired_at timestamp(6) with time zone,
    lease_expires_at timestamp(6) with time zone,
    lease_fencing_token bigint DEFAULT 0 NOT NULL,
    last_safe_error_code character varying(100),
    last_error_at timestamp(6) with time zone,
    safe_context jsonb DEFAULT '{}'::jsonb NOT NULL,
    attention_reason_code character varying(100),
    attention_requested_at timestamp(6) with time zone,
    resolution_code character varying(100),
    resolution_actor_id character varying(255),
    resolution_audit_event_id uuid,
    resolved_at timestamp(6) with time zone,
    created_by character varying(255) NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_outbound_reconciliation_attempts CHECK ((attempt_count <= max_attempts)),
    CONSTRAINT ck_outbound_reconciliation_attention CHECK ((((attention_reason_code IS NULL) AND (attention_requested_at IS NULL) AND ((status)::text <> 'operator_attention'::text)) OR ((attention_reason_code IS NOT NULL) AND (btrim((attention_reason_code)::text) <> ''::text) AND (attention_requested_at IS NOT NULL) AND ((status)::text = ANY (ARRAY[('operator_attention'::character varying)::text, ('resolved'::character varying)::text, ('cancelled'::character varying)::text]))))),
    CONSTRAINT ck_outbound_reconciliation_error CHECK ((((last_safe_error_code IS NULL) AND (last_error_at IS NULL)) OR ((last_safe_error_code IS NOT NULL) AND (btrim((last_safe_error_code)::text) <> ''::text) AND (last_error_at IS NOT NULL)))),
    CONSTRAINT ck_outbound_reconciliation_lease CHECK (((((status)::text = 'running'::text) AND (lease_owner IS NOT NULL) AND (btrim((lease_owner)::text) <> ''::text) AND (lease_acquired_at IS NOT NULL) AND (lease_expires_at IS NOT NULL) AND (lease_expires_at > lease_acquired_at) AND (lease_fencing_token > 0)) OR (((status)::text <> 'running'::text) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)))),
    CONSTRAINT ck_outbound_reconciliation_queue CHECK (((((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('retry'::character varying)::text])) AND (next_attempt_at IS NOT NULL)) OR (((status)::text <> ALL (ARRAY[('pending'::character varying)::text, ('retry'::character varying)::text])) AND (next_attempt_at IS NULL)))),
    CONSTRAINT ck_outbound_reconciliation_resolution CHECK (((((status)::text = ANY (ARRAY[('resolved'::character varying)::text, ('cancelled'::character varying)::text])) AND (resolution_code IS NOT NULL) AND (btrim((resolution_code)::text) <> ''::text) AND (resolution_actor_id IS NOT NULL) AND (btrim((resolution_actor_id)::text) <> ''::text) AND (resolved_at IS NOT NULL)) OR (((status)::text <> ALL (ARRAY[('resolved'::character varying)::text, ('cancelled'::character varying)::text])) AND (resolution_code IS NULL) AND (resolution_actor_id IS NULL) AND (resolution_audit_event_id IS NULL) AND (resolved_at IS NULL)))),
    CONSTRAINT outbound_reconciliation_cases_attempt_count_check CHECK ((attempt_count >= 0)),
    CONSTRAINT outbound_reconciliation_cases_check CHECK (((last_attempt_at IS NULL) OR (last_attempt_at >= created_at))),
    CONSTRAINT outbound_reconciliation_cases_check1 CHECK (((last_error_at IS NULL) OR (last_error_at >= created_at))),
    CONSTRAINT outbound_reconciliation_cases_check2 CHECK (((attention_requested_at IS NULL) OR (attention_requested_at >= created_at))),
    CONSTRAINT outbound_reconciliation_cases_check3 CHECK (((resolved_at IS NULL) OR (resolved_at >= created_at))),
    CONSTRAINT outbound_reconciliation_cases_check4 CHECK ((updated_at >= created_at)),
    CONSTRAINT outbound_reconciliation_cases_created_by_check CHECK ((btrim((created_by)::text) <> ''::text)),
    CONSTRAINT outbound_reconciliation_cases_generation_check CHECK ((generation > 0)),
    CONSTRAINT outbound_reconciliation_cases_lease_fencing_token_check CHECK ((lease_fencing_token >= 0)),
    CONSTRAINT outbound_reconciliation_cases_max_attempts_check CHECK ((max_attempts > 0)),
    CONSTRAINT outbound_reconciliation_cases_reason_code_check CHECK ((btrim((reason_code)::text) <> ''::text)),
    CONSTRAINT outbound_reconciliation_cases_safe_context_check CHECK ((jsonb_typeof(safe_context) = 'object'::text)),
    CONSTRAINT outbound_reconciliation_cases_status_check CHECK (((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('running'::character varying)::text, ('retry'::character varying)::text, ('operator_attention'::character varying)::text, ('resolved'::character varying)::text, ('cancelled'::character varying)::text])))
);


ALTER TABLE public.outbound_reconciliation_cases OWNER TO fiatless_schema_owner;

--
-- Name: signed_transaction_intents; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.signed_transaction_intents (
    id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    signing_generation bigint NOT NULL,
    withdrawal_fencing_token bigint NOT NULL,
    protocol character varying(16) NOT NULL,
    protocol_identity jsonb NOT NULL,
    evm_nonce_allocation_id uuid,
    tx_hash text NOT NULL,
    signed_transaction_bytes bytea NOT NULL,
    signed_transaction_sha256 bytea NOT NULL,
    serializer character varying(64) NOT NULL,
    signer_key_reference character varying(512) NOT NULL,
    signer_key_version character varying(255) NOT NULL,
    signed_by character varying(255) NOT NULL,
    signed_at timestamp(6) with time zone NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_signed_transaction_intents_protocol_nonce CHECK (((((protocol)::text = 'evm'::text) AND (evm_nonce_allocation_id IS NOT NULL)) OR (((protocol)::text <> 'evm'::text) AND (evm_nonce_allocation_id IS NULL)))),
    CONSTRAINT signed_transaction_intents_check CHECK ((signed_at >= (created_at - '00:10:00'::interval))),
    CONSTRAINT signed_transaction_intents_protocol_check CHECK (((protocol)::text = ANY (ARRAY[('evm'::character varying)::text, ('tron'::character varying)::text, ('solana'::character varying)::text, ('xrpl'::character varying)::text, ('bitcoin'::character varying)::text]))),
    CONSTRAINT signed_transaction_intents_protocol_identity_check CHECK ((jsonb_typeof(protocol_identity) = 'object'::text)),
    CONSTRAINT signed_transaction_intents_serializer_check CHECK ((btrim((serializer)::text) <> ''::text)),
    CONSTRAINT signed_transaction_intents_signed_by_check CHECK ((btrim((signed_by)::text) <> ''::text)),
    CONSTRAINT signed_transaction_intents_signed_transaction_bytes_check CHECK (((octet_length(signed_transaction_bytes) >= 1) AND (octet_length(signed_transaction_bytes) <= 1048576))),
    CONSTRAINT signed_transaction_intents_signed_transaction_sha256_check CHECK ((octet_length(signed_transaction_sha256) = 32)),
    CONSTRAINT signed_transaction_intents_signer_key_reference_check CHECK ((btrim((signer_key_reference)::text) <> ''::text)),
    CONSTRAINT signed_transaction_intents_signer_key_version_check CHECK ((btrim((signer_key_version)::text) <> ''::text)),
    CONSTRAINT signed_transaction_intents_signing_generation_check CHECK ((signing_generation > 0)),
    CONSTRAINT signed_transaction_intents_tx_hash_check CHECK ((btrim(tx_hash) <> ''::text)),
    CONSTRAINT signed_transaction_intents_withdrawal_fencing_token_check CHECK ((withdrawal_fencing_token > 0))
);


ALTER TABLE public.signed_transaction_intents OWNER TO fiatless_schema_owner;

--
-- Name: solana_transaction_intents; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.solana_transaction_intents (
    signed_transaction_intent_id uuid CONSTRAINT solana_transaction_intents_signed_transaction_intent_i_not_null NOT NULL,
    withdrawal_id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    recent_blockhash text NOT NULL,
    last_valid_block_height bigint NOT NULL,
    signed_at_block_height bigint NOT NULL,
    source_address text NOT NULL,
    destination_address text NOT NULL,
    amount_lamports bigint,
    fee_lamports bigint NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    token_mint text,
    token_amount numeric(78,0),
    source_token_account text,
    destination_token_account text,
    rent_lamports bigint DEFAULT 0 NOT NULL,
    CONSTRAINT ck_solana_transaction_intents_asset_shape CHECK ((((amount_lamports IS NOT NULL) AND (token_mint IS NULL) AND (token_amount IS NULL) AND (source_token_account IS NULL) AND (destination_token_account IS NULL) AND (rent_lamports = 0)) OR ((amount_lamports IS NULL) AND (token_mint IS NOT NULL) AND (token_amount IS NOT NULL) AND (source_token_account IS NOT NULL) AND (destination_token_account IS NOT NULL) AND (source_token_account <> destination_token_account)))),
    CONSTRAINT ck_solana_transaction_intents_window CHECK (((last_valid_block_height > signed_at_block_height) AND (last_valid_block_height <= (signed_at_block_height + 150)))),
    CONSTRAINT solana_transaction_intents_amount_lamports_check CHECK (((amount_lamports > 0) AND (amount_lamports <= '1000000000000000000'::bigint))),
    CONSTRAINT solana_transaction_intents_check CHECK (((destination_address ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$'::text) AND (destination_address <> source_address))),
    CONSTRAINT solana_transaction_intents_destination_token_account_check CHECK ((destination_token_account ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$'::text)),
    CONSTRAINT solana_transaction_intents_fee_lamports_check CHECK (((fee_lamports > 0) AND (fee_lamports <= 1000000000))),
    CONSTRAINT solana_transaction_intents_last_valid_block_height_check CHECK ((last_valid_block_height > 0)),
    CONSTRAINT solana_transaction_intents_recent_blockhash_check CHECK ((recent_blockhash ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$'::text)),
    CONSTRAINT solana_transaction_intents_rent_lamports_check CHECK (((rent_lamports >= 0) AND (rent_lamports <= 100000000))),
    CONSTRAINT solana_transaction_intents_signed_at_block_height_check CHECK ((signed_at_block_height > 0)),
    CONSTRAINT solana_transaction_intents_source_address_check CHECK ((source_address ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$'::text)),
    CONSTRAINT solana_transaction_intents_source_token_account_check CHECK ((source_token_account ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$'::text)),
    CONSTRAINT solana_transaction_intents_token_amount_check CHECK (((token_amount > (0)::numeric) AND (token_amount <= '18446744073709551615'::numeric))),
    CONSTRAINT solana_transaction_intents_token_mint_check CHECK ((token_mint ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$'::text))
);


ALTER TABLE public.solana_transaction_intents OWNER TO fiatless_schema_owner;

--
-- Name: tron_transaction_intents; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.tron_transaction_intents (
    signed_transaction_intent_id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    ref_block_number bigint NOT NULL,
    ref_block_bytes bytea NOT NULL,
    ref_block_hash bytea NOT NULL,
    transaction_timestamp timestamp(6) with time zone NOT NULL,
    expiration timestamp(6) with time zone NOT NULL,
    fee_limit_sun bigint NOT NULL,
    source_address text NOT NULL,
    destination_address text NOT NULL,
    contract_address text,
    amount_sun numeric NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_tron_transaction_intents_window CHECK (((expiration > transaction_timestamp) AND (expiration <= (transaction_timestamp + '24:00:00'::interval)))),
    CONSTRAINT tron_transaction_intents_amount_sun_check CHECK (((amount_sun > (0)::numeric) AND (amount_sun = trunc(amount_sun)) AND ((amount_sun)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])))),
    CONSTRAINT tron_transaction_intents_check CHECK (((destination_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) AND (destination_address <> source_address))),
    CONSTRAINT tron_transaction_intents_check1 CHECK (((contract_address IS NULL) OR ((contract_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) AND (contract_address <> source_address)))),
    CONSTRAINT tron_transaction_intents_check2 CHECK ((transaction_timestamp >= (created_at - '00:10:00'::interval))),
    CONSTRAINT tron_transaction_intents_fee_limit_sun_check CHECK ((fee_limit_sun >= 0)),
    CONSTRAINT tron_transaction_intents_ref_block_bytes_check CHECK ((octet_length(ref_block_bytes) = 2)),
    CONSTRAINT tron_transaction_intents_ref_block_hash_check CHECK ((octet_length(ref_block_hash) = 8)),
    CONSTRAINT tron_transaction_intents_ref_block_number_check CHECK ((ref_block_number >= 0)),
    CONSTRAINT tron_transaction_intents_source_address_check CHECK ((source_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text))
);


ALTER TABLE public.tron_transaction_intents OWNER TO fiatless_schema_owner;

--
-- Name: xrpl_account_reserves; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.xrpl_account_reserves (
    blockchain_id uuid NOT NULL,
    account_address text NOT NULL,
    xrp_balance_drops bigint NOT NULL,
    owner_count integer NOT NULL,
    reserve_base_drops bigint NOT NULL,
    reserve_increment_drops bigint NOT NULL,
    observed_ledger bigint NOT NULL,
    observed_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT xrpl_account_reserves_account_address_check CHECK ((account_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)),
    CONSTRAINT xrpl_account_reserves_observed_ledger_check CHECK (((observed_ledger > 0) AND (observed_ledger <= '4294967295'::bigint))),
    CONSTRAINT xrpl_account_reserves_owner_count_check CHECK ((owner_count >= 0)),
    CONSTRAINT xrpl_account_reserves_reserve_base_drops_check CHECK ((reserve_base_drops > 0)),
    CONSTRAINT xrpl_account_reserves_reserve_increment_drops_check CHECK ((reserve_increment_drops > 0)),
    CONSTRAINT xrpl_account_reserves_xrp_balance_drops_check CHECK (((xrp_balance_drops >= 0) AND (xrp_balance_drops <= '100000000000000000'::bigint)))
);


ALTER TABLE public.xrpl_account_reserves OWNER TO fiatless_schema_owner;

--
-- Name: xrpl_supported_issuers; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.xrpl_supported_issuers (
    blockchain_id uuid NOT NULL,
    issuer_address text NOT NULL,
    requires_authorization boolean NOT NULL,
    approved_by text NOT NULL,
    reason text NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT xrpl_supported_issuers_approved_by_check CHECK (((btrim(approved_by) <> ''::text) AND (length(approved_by) <= 255))),
    CONSTRAINT xrpl_supported_issuers_issuer_address_check CHECK ((issuer_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)),
    CONSTRAINT xrpl_supported_issuers_reason_check CHECK (((btrim(reason) <> ''::text) AND (length(reason) <= 1000)))
);


ALTER TABLE public.xrpl_supported_issuers OWNER TO fiatless_schema_owner;

--
-- Name: xrpl_transaction_intents; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.xrpl_transaction_intents (
    signed_transaction_intent_id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    account_sequence bigint NOT NULL,
    last_ledger_sequence bigint NOT NULL,
    signed_at_ledger bigint NOT NULL,
    source_address text NOT NULL,
    destination_address text NOT NULL,
    destination_tag bigint,
    amount_drops bigint,
    fee_drops bigint NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    issued_currency text,
    issued_issuer text,
    issued_value numeric,
    CONSTRAINT ck_xrpl_transaction_intents_issued_currency CHECK (((issued_currency IS NULL) OR ((issued_currency <> 'XRP'::text) AND ((length(issued_currency) = 3) OR (issued_currency ~ '^[0-9A-F]{40}$'::text))))),
    CONSTRAINT ck_xrpl_transaction_intents_issued_issuer CHECK (((issued_issuer IS NULL) OR (issued_issuer ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text))),
    CONSTRAINT ck_xrpl_transaction_intents_issued_value CHECK (((issued_value IS NULL) OR ((issued_value > (0)::numeric) AND ((issued_value)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text]))))),
    CONSTRAINT ck_xrpl_transaction_intents_one_amount CHECK ((((amount_drops IS NOT NULL) AND (issued_currency IS NULL) AND (issued_issuer IS NULL) AND (issued_value IS NULL)) OR ((amount_drops IS NULL) AND (issued_currency IS NOT NULL) AND (issued_issuer IS NOT NULL) AND (issued_value IS NOT NULL)))),
    CONSTRAINT ck_xrpl_transaction_intents_window CHECK (((last_ledger_sequence > signed_at_ledger) AND (last_ledger_sequence <= (signed_at_ledger + 256)))),
    CONSTRAINT xrpl_transaction_intents_account_sequence_check CHECK (((account_sequence > 0) AND (account_sequence <= '4294967295'::bigint))),
    CONSTRAINT xrpl_transaction_intents_amount_drops_check CHECK (((amount_drops > 0) AND (amount_drops <= '100000000000000000'::bigint))),
    CONSTRAINT xrpl_transaction_intents_check CHECK (((destination_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text) AND (destination_address <> source_address))),
    CONSTRAINT xrpl_transaction_intents_destination_tag_check CHECK (((destination_tag IS NULL) OR ((destination_tag >= 0) AND (destination_tag <= '4294967295'::bigint)))),
    CONSTRAINT xrpl_transaction_intents_fee_drops_check CHECK (((fee_drops > 0) AND (fee_drops <= 1000000000))),
    CONSTRAINT xrpl_transaction_intents_last_ledger_sequence_check CHECK (((last_ledger_sequence > 0) AND (last_ledger_sequence <= '4294967295'::bigint))),
    CONSTRAINT xrpl_transaction_intents_signed_at_ledger_check CHECK (((signed_at_ledger > 0) AND (signed_at_ledger <= '4294967295'::bigint))),
    CONSTRAINT xrpl_transaction_intents_source_address_check CHECK ((source_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text))
);


ALTER TABLE public.xrpl_transaction_intents OWNER TO fiatless_schema_owner;

--
-- Name: xrpl_trust_lines; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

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
    observed_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT xrpl_trust_lines_account_address_check CHECK ((account_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)),
    CONSTRAINT xrpl_trust_lines_balance_check CHECK (((balance)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text]))),
    CONSTRAINT xrpl_trust_lines_observed_ledger_check CHECK (((observed_ledger > 0) AND (observed_ledger <= '4294967295'::bigint))),
    CONSTRAINT xrpl_trust_lines_trust_limit_check CHECK (((trust_limit >= (0)::numeric) AND ((trust_limit)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text]))))
);


ALTER TABLE public.xrpl_trust_lines OWNER TO fiatless_schema_owner;

--
-- Name: idx_bitcoin_transaction_intents_reservation; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_bitcoin_transaction_intents_reservation ON public.bitcoin_transaction_intents USING btree (reservation_id);

--
-- Name: idx_bitcoin_transaction_intents_withdrawal; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_bitcoin_transaction_intents_withdrawal ON public.bitcoin_transaction_intents USING btree (withdrawal_id, created_at DESC);

--
-- Name: idx_evm_nonce_allocations_reconciliation; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_nonce_allocations_reconciliation ON public.evm_nonce_allocations USING btree (updated_at, id) WHERE ((status)::text = 'reconciliation_required'::text);

--
-- Name: idx_outbound_broadcast_attempts_reconciliation; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_outbound_broadcast_attempts_reconciliation ON public.outbound_broadcast_attempts USING btree (reconciliation_case_id, reconciliation_fencing_token, attempt_number) WHERE (reconciliation_case_id IS NOT NULL);

--
-- Name: idx_outbound_broadcast_attempts_started; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_outbound_broadcast_attempts_started ON public.outbound_broadcast_attempts USING btree (started_at, id) WHERE ((status)::text = 'started'::text);

--
-- Name: idx_outbound_reconciliation_attention; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_outbound_reconciliation_attention ON public.outbound_reconciliation_cases USING btree (attention_requested_at, id) WHERE ((status)::text = 'operator_attention'::text);

--
-- Name: idx_outbound_reconciliation_expired_lease; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_outbound_reconciliation_expired_lease ON public.outbound_reconciliation_cases USING btree (lease_expires_at, id) WHERE ((status)::text = 'running'::text);

--
-- Name: idx_outbound_reconciliation_ready; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_outbound_reconciliation_ready ON public.outbound_reconciliation_cases USING btree (next_attempt_at, created_at, id) WHERE ((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('retry'::character varying)::text]));

--
-- Name: idx_solana_transaction_intents_expiry; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_solana_transaction_intents_expiry ON public.solana_transaction_intents USING btree (last_valid_block_height, signed_transaction_intent_id);

--
-- Name: idx_solana_transaction_intents_withdrawal; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_solana_transaction_intents_withdrawal ON public.solana_transaction_intents USING btree (withdrawal_id, last_valid_block_height DESC);

--
-- Name: idx_tron_transaction_intents_expiration; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_tron_transaction_intents_expiration ON public.tron_transaction_intents USING btree (expiration, signed_transaction_intent_id);

--
-- Name: idx_tron_transaction_intents_withdrawal; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_tron_transaction_intents_withdrawal ON public.tron_transaction_intents USING btree (withdrawal_id, expiration DESC);

--
-- Name: idx_withdrawal_reservations_account_active; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_withdrawal_reservations_account_active ON public.withdrawal_reservations USING btree (project_asset_account_id, created_at, id) WHERE ((status)::text = 'active'::text);

--
-- Name: idx_withdrawals_chain_transaction; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_withdrawals_chain_transaction ON public.withdrawals USING btree (chain_transaction_id) WHERE (chain_transaction_id IS NOT NULL);

--
-- Name: idx_withdrawals_expired_lease; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_withdrawals_expired_lease ON public.withdrawals USING btree (lease_expires_at, id) WHERE ((status)::text = 'signing'::text);

--
-- Name: idx_withdrawals_project_listing; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_withdrawals_project_listing ON public.withdrawals USING btree (project_id, created_at DESC, id DESC);

--
-- Name: idx_withdrawals_ready; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_withdrawals_ready ON public.withdrawals USING btree (next_attempt_at, created_at, id) WHERE ((status)::text = 'queued'::text);

--
-- Name: idx_xrpl_transaction_intents_expiry; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_xrpl_transaction_intents_expiry ON public.xrpl_transaction_intents USING btree (last_ledger_sequence, signed_transaction_intent_id);

--
-- Name: idx_xrpl_transaction_intents_sequence; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_xrpl_transaction_intents_sequence ON public.xrpl_transaction_intents USING btree (blockchain_id, source_address, account_sequence);

--
-- Name: idx_xrpl_transaction_intents_withdrawal; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_xrpl_transaction_intents_withdrawal ON public.xrpl_transaction_intents USING btree (withdrawal_id, last_ledger_sequence DESC);

--
-- Name: idx_xrpl_trust_lines_asset; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_xrpl_trust_lines_asset ON public.xrpl_trust_lines USING btree (chain_asset_id, account_address);

--
-- Name: uq_evm_nonce_allocations_one_nonterminal_per_state; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_evm_nonce_allocations_one_nonterminal_per_state ON public.evm_nonce_allocations USING btree (nonce_state_id) WHERE ((status)::text = ANY (ARRAY[('allocated'::character varying)::text, ('signed'::character varying)::text, ('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text]));

--
-- Name: uq_withdrawal_reservations_active; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_withdrawal_reservations_active ON public.withdrawal_reservations USING btree (withdrawal_id, purpose) WHERE ((status)::text = 'active'::text);

--
-- Name: uq_withdrawals_outbound_identity; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_withdrawals_outbound_identity ON public.withdrawals USING btree (id, project_id, blockchain_id, chain_asset_id);

--
-- Name: uq_withdrawals_outbound_scope; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_withdrawals_outbound_scope ON public.withdrawals USING btree (id, project_id, blockchain_id);

COMMIT;
