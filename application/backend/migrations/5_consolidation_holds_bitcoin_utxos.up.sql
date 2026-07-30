BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 5 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- v1 baseline version 5 — consolidation holds bitcoin utxos.
--
-- Part of the compact baseline that replaced versions 1-112. The audited
-- pre-squash stream is tag legacy-migration-baseline-v0; this file is the
-- END STATE of the objects it owns, not a replay of how they got there.

--
-- Name: evm_sweep_erc20_plan_legs; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_erc20_plan_legs (
    id uuid NOT NULL,
    erc20_plan_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    ordinal smallint NOT NULL,
    kind character varying(32) NOT NULL,
    depends_on_leg_id uuid,
    from_address text NOT NULL,
    to_address text NOT NULL,
    value_atomic numeric NOT NULL,
    calldata bytea NOT NULL,
    calldata_digest text NOT NULL,
    fee_observed_block_position bigint NOT NULL,
    fee_observed_block_hash text NOT NULL,
    fee_observed_base_fee_atomic numeric NOT NULL,
    fee_provider character varying(100) NOT NULL,
    fee_mode character varying(16) NOT NULL,
    gas_limit bigint NOT NULL,
    legacy_gas_price_atomic numeric NOT NULL,
    max_priority_fee_atomic numeric NOT NULL,
    max_fee_per_gas_atomic numeric NOT NULL,
    maximum_fee_atomic numeric NOT NULL,
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_addresses CHECK ((from_address <> to_address)),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_dependency CHECK (((depends_on_leg_id IS NULL) OR (depends_on_leg_id <> id))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_anchor CHECK (((fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_mode CHECK (((fee_mode)::text = ANY (ARRAY[('legacy'::character varying)::text, ('eip1559'::character varying)::text, ('tron_resource'::character varying)::text, ('solana_lamports'::character varying)::text]))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_shape CHECK (((((fee_mode)::text = 'legacy'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit > 0) AND (legacy_gas_price_atomic > (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic = ((gas_limit)::numeric * legacy_gas_price_atomic))) OR (((fee_mode)::text = 'eip1559'::text) AND (gas_limit > 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic > (0)::numeric) AND (max_fee_per_gas_atomic >= max_priority_fee_atomic) AND (maximum_fee_atomic = ((gas_limit)::numeric * max_fee_per_gas_atomic))) OR (((fee_mode)::text = 'tron_resource'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)) OR (((fee_mode)::text = 'solana_lamports'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_from_address_shape CHECK ((((from_address ~ '^0x[0-9a-f]{40}$'::text) OR (from_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (from_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (from_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (from_address <> '0x0000000000000000000000000000000000000000'::text) AND (from_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (from_address <> '11111111111111111111111111111111'::text) AND (from_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (from_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (from_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_gas_limit CHECK ((gas_limit >= 0)),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_kind_shape CHECK (((((kind)::text = 'gas_top_up'::text) AND (ordinal = 0) AND (depends_on_leg_id IS NULL) AND (value_atomic > (0)::numeric) AND (octet_length(calldata) = 0)) OR (((kind)::text = 'token_transfer'::text) AND (value_atomic = (0)::numeric) AND (octet_length(calldata) = ANY (ARRAY[10, 68])) AND (((ordinal = 0) AND (depends_on_leg_id IS NULL)) OR ((ordinal = 1) AND (depends_on_leg_id IS NOT NULL)))))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_legacy_price CHECK ((((legacy_gas_price_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (legacy_gas_price_atomic >= (0)::numeric) AND (legacy_gas_price_atomic = trunc(legacy_gas_price_atomic)) AND (legacy_gas_price_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_max_fee_per_gas CHECK ((((max_fee_per_gas_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (max_fee_per_gas_atomic >= (0)::numeric) AND (max_fee_per_gas_atomic = trunc(max_fee_per_gas_atomic)) AND (max_fee_per_gas_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_maximum_fee CHECK ((((maximum_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (maximum_fee_atomic > (0)::numeric) AND (maximum_fee_atomic = trunc(maximum_fee_atomic)) AND (maximum_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_observed_base_fee CHECK ((((fee_observed_base_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (fee_observed_base_fee_atomic >= (0)::numeric) AND (fee_observed_base_fee_atomic = trunc(fee_observed_base_fee_atomic)) AND (fee_observed_base_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_priority_fee CHECK ((((max_priority_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (max_priority_fee_atomic >= (0)::numeric) AND (max_priority_fee_atomic = trunc(max_priority_fee_atomic)) AND (max_priority_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_to_address_shape CHECK ((((to_address ~ '^0x[0-9a-f]{40}$'::text) OR (to_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (to_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (to_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (to_address <> '0x0000000000000000000000000000000000000000'::text) AND (to_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (to_address <> '11111111111111111111111111111111'::text) AND (to_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (to_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (to_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_value CHECK ((((value_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (value_atomic >= (0)::numeric) AND (value_atomic = trunc(value_atomic)) AND (value_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT evm_sweep_erc20_plan_legs_calldata_digest_check CHECK ((calldata_digest ~ '^sha256:[0-9a-f]{64}$'::text)),
    CONSTRAINT evm_sweep_erc20_plan_legs_fee_observed_block_position_check CHECK ((fee_observed_block_position >= 0)),
    CONSTRAINT evm_sweep_erc20_plan_legs_fee_provider_check CHECK (((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT evm_sweep_erc20_plan_legs_kind_check CHECK (((kind)::text = ANY (ARRAY[('gas_top_up'::character varying)::text, ('token_transfer'::character varying)::text]))),
    CONSTRAINT evm_sweep_erc20_plan_legs_ordinal_check CHECK (((ordinal >= 0) AND (ordinal <= 1)))
);


ALTER TABLE public.evm_sweep_erc20_plan_legs OWNER TO fiatless_schema_owner;

--
-- Name: evm_sweep_fee_reservations; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_fee_reservations (
    id uuid NOT NULL,
    evm_sweep_item_id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    native_chain_asset_id uuid NOT NULL,
    project_asset_account_id uuid NOT NULL,
    native_plan_id uuid,
    erc20_plan_id uuid,
    plan_generation bigint NOT NULL,
    amount numeric NOT NULL,
    raw_amount text NOT NULL,
    reservation_token uuid NOT NULL,
    reserved_by character varying(255) NOT NULL,
    status character varying(16) DEFAULT 'active'::character varying NOT NULL,
    release_reason_code character varying(100),
    released_by character varying(255),
    terminal_at timestamp(6) with time zone,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    settlement_posting_id uuid,
    CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle CHECK (((((status)::text = 'active'::text) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NULL) AND (settlement_posting_id IS NULL)) OR (((status)::text = 'released'::text) AND ((release_reason_code)::text = ANY (ARRAY[('session_cancelled'::character varying)::text, ('expired_without_inclusion'::character varying)::text, ('preparation_attempts_exhausted'::character varying)::text])) AND (released_by IS NOT NULL) AND (btrim((released_by)::text) <> ''::text) AND (terminal_at IS NOT NULL) AND (updated_at >= terminal_at) AND (settlement_posting_id IS NULL)) OR (((status)::text = 'consumed'::text) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NOT NULL) AND (updated_at >= terminal_at) AND (settlement_posting_id IS NOT NULL)))),
    CONSTRAINT ck_evm_sweep_fee_reservations_plan CHECK (((native_plan_id IS NOT NULL) <> (erc20_plan_id IS NOT NULL))),
    CONSTRAINT ck_evm_sweep_fee_reservations_status CHECK (((status)::text = ANY (ARRAY[('active'::character varying)::text, ('released'::character varying)::text, ('consumed'::character varying)::text]))),
    CONSTRAINT evm_sweep_fee_reservations_amount_check CHECK (((amount > (0)::numeric) AND ((amount)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])))),
    CONSTRAINT evm_sweep_fee_reservations_check CHECK (((btrim(raw_amount) <> ''::text) AND (raw_amount = (amount)::text))),
    CONSTRAINT evm_sweep_fee_reservations_check1 CHECK (((terminal_at IS NULL) OR (terminal_at >= created_at))),
    CONSTRAINT evm_sweep_fee_reservations_check2 CHECK ((updated_at >= created_at)),
    CONSTRAINT evm_sweep_fee_reservations_plan_generation_check CHECK ((plan_generation > 0)),
    CONSTRAINT evm_sweep_fee_reservations_reserved_by_check CHECK ((btrim((reserved_by)::text) <> ''::text))
);


ALTER TABLE public.evm_sweep_fee_reservations OWNER TO fiatless_schema_owner;

--
-- Name: evm_sweep_leg_executions; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_leg_executions (
    id uuid NOT NULL,
    evm_sweep_item_id uuid NOT NULL,
    session_id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    fee_reservation_id uuid NOT NULL,
    native_plan_id uuid,
    erc20_plan_id uuid,
    erc20_plan_leg_id uuid,
    plan_generation bigint NOT NULL,
    leg_ordinal smallint NOT NULL,
    kind character varying(32) NOT NULL,
    source_address text NOT NULL,
    destination_address text NOT NULL,
    status character varying(32) DEFAULT 'queued'::character varying NOT NULL,
    lease_owner character varying(255),
    lease_acquired_at timestamp(6) with time zone,
    lease_expires_at timestamp(6) with time zone,
    lease_fencing_token bigint DEFAULT 0 NOT NULL,
    attempt_count integer DEFAULT 0 NOT NULL,
    max_attempts integer DEFAULT 20 NOT NULL,
    last_attempt_at timestamp(6) with time zone,
    failure_code character varying(100),
    attention_reason_code character varying(100),
    attention_requested_at timestamp(6) with time zone,
    cancelled_by character varying(255),
    cancel_reason_code character varying(100),
    cancelled_at timestamp(6) with time zone,
    created_by character varying(255) NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_evm_sweep_leg_executions_attempts CHECK ((attempt_count <= max_attempts)),
    CONSTRAINT ck_evm_sweep_leg_executions_destination_address_shape CHECK ((((destination_address ~ '^0x[0-9a-f]{40}$'::text) OR (destination_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (destination_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (destination_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (destination_address <> '0x0000000000000000000000000000000000000000'::text) AND (destination_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (destination_address <> '11111111111111111111111111111111'::text) AND (destination_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (destination_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (destination_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text) AND (destination_address <> source_address))),
    CONSTRAINT ck_evm_sweep_leg_executions_kind CHECK (((kind)::text = ANY (ARRAY[('native_transfer'::character varying)::text, ('token_transfer'::character varying)::text, ('gas_top_up'::character varying)::text]))),
    CONSTRAINT ck_evm_sweep_leg_executions_lease CHECK (((((status)::text = 'signing'::text) AND (lease_owner IS NOT NULL) AND (btrim((lease_owner)::text) <> ''::text) AND (lease_acquired_at IS NOT NULL) AND (lease_expires_at IS NOT NULL) AND (lease_expires_at > lease_acquired_at) AND (lease_fencing_token > 0) AND (attempt_count > 0) AND (last_attempt_at IS NOT NULL)) OR (((status)::text <> 'signing'::text) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)))),
    CONSTRAINT ck_evm_sweep_leg_executions_plan_shape CHECK (((((kind)::text = 'native_transfer'::text) AND (native_plan_id IS NOT NULL) AND (erc20_plan_id IS NULL) AND (erc20_plan_leg_id IS NULL)) OR (((kind)::text = ANY (ARRAY[('token_transfer'::character varying)::text, ('gas_top_up'::character varying)::text])) AND (native_plan_id IS NULL) AND (erc20_plan_id IS NOT NULL) AND (erc20_plan_leg_id IS NOT NULL)))),
    CONSTRAINT ck_evm_sweep_leg_executions_source_address_shape CHECK ((((source_address ~ '^0x[0-9a-f]{40}$'::text) OR (source_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (source_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (source_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (source_address <> '0x0000000000000000000000000000000000000000'::text) AND (source_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (source_address <> '11111111111111111111111111111111'::text) AND (source_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT ck_evm_sweep_leg_executions_status CHECK (((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('signing'::character varying)::text, ('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text, ('failed'::character varying)::text, ('operator_attention'::character varying)::text, ('cancelled'::character varying)::text, ('settled'::character varying)::text, ('reorg_pending'::character varying)::text, ('expired_unsent'::character varying)::text]))),
    CONSTRAINT ck_evm_sweep_leg_executions_terminal_shape CHECK (((((status)::text = 'failed'::text) AND (failure_code IS NOT NULL) AND (btrim((failure_code)::text) <> ''::text) AND (attention_reason_code IS NULL) AND (attention_requested_at IS NULL) AND (cancelled_by IS NULL) AND (cancel_reason_code IS NULL) AND (cancelled_at IS NULL)) OR (((status)::text = 'operator_attention'::text) AND (failure_code IS NULL) AND (attention_reason_code IS NOT NULL) AND (btrim((attention_reason_code)::text) <> ''::text) AND (attention_requested_at IS NOT NULL) AND (cancelled_by IS NULL) AND (cancel_reason_code IS NULL) AND (cancelled_at IS NULL)) OR (((status)::text = 'cancelled'::text) AND (failure_code IS NULL) AND (attention_reason_code IS NULL) AND (attention_requested_at IS NULL) AND (cancelled_by IS NOT NULL) AND (btrim((cancelled_by)::text) <> ''::text) AND (cancel_reason_code IS NOT NULL) AND (btrim((cancel_reason_code)::text) <> ''::text) AND (cancelled_at IS NOT NULL)) OR (((status)::text <> ALL (ARRAY[('failed'::character varying)::text, ('operator_attention'::character varying)::text, ('cancelled'::character varying)::text])) AND (failure_code IS NULL) AND (attention_reason_code IS NULL) AND (attention_requested_at IS NULL) AND (cancelled_by IS NULL) AND (cancel_reason_code IS NULL) AND (cancelled_at IS NULL)))),
    CONSTRAINT evm_sweep_leg_executions_attempt_count_check CHECK ((attempt_count >= 0)),
    CONSTRAINT evm_sweep_leg_executions_check1 CHECK (((last_attempt_at IS NULL) OR (last_attempt_at >= created_at))),
    CONSTRAINT evm_sweep_leg_executions_check2 CHECK (((attention_requested_at IS NULL) OR (attention_requested_at >= created_at))),
    CONSTRAINT evm_sweep_leg_executions_check3 CHECK (((cancelled_at IS NULL) OR (cancelled_at >= created_at))),
    CONSTRAINT evm_sweep_leg_executions_check4 CHECK ((updated_at >= created_at)),
    CONSTRAINT evm_sweep_leg_executions_created_by_check CHECK ((btrim((created_by)::text) <> ''::text)),
    CONSTRAINT evm_sweep_leg_executions_lease_fencing_token_check CHECK ((lease_fencing_token >= 0)),
    CONSTRAINT evm_sweep_leg_executions_leg_ordinal_check CHECK ((leg_ordinal >= 0)),
    CONSTRAINT evm_sweep_leg_executions_max_attempts_check CHECK ((max_attempts > 0)),
    CONSTRAINT evm_sweep_leg_executions_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT evm_sweep_leg_executions_plan_generation_check CHECK ((plan_generation > 0))
);


ALTER TABLE public.evm_sweep_leg_executions OWNER TO fiatless_schema_owner;

--
-- Name: evm_sweep_native_plans; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_native_plans (
    id uuid NOT NULL,
    evm_sweep_item_id uuid NOT NULL,
    balance_observation_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    outcome character varying(32) NOT NULL,
    source_address text NOT NULL,
    destination_address text NOT NULL,
    eip155_chain_id bigint,
    sweep_policy_digest text NOT NULL,
    balance_ceiling_atomic numeric NOT NULL,
    minimum_sweep_amount_atomic numeric NOT NULL,
    retain_amount_atomic numeric NOT NULL,
    fee_policy character varying(16) NOT NULL,
    fee_mode character varying(16) NOT NULL,
    fee_policy_digest text NOT NULL,
    fee_provider character varying(100) NOT NULL,
    fee_observed_block_position bigint NOT NULL,
    fee_observed_block_hash text NOT NULL,
    fee_observed_base_fee_atomic numeric NOT NULL,
    gas_limit bigint NOT NULL,
    legacy_gas_price_atomic numeric NOT NULL,
    max_priority_fee_atomic numeric NOT NULL,
    max_fee_per_gas_atomic numeric NOT NULL,
    maximum_fee_atomic numeric NOT NULL,
    amount_atomic numeric NOT NULL,
    planned_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    plan_generation bigint NOT NULL,
    fee_quote_started_at timestamp(6) with time zone,
    CONSTRAINT ck_evm_sweep_native_plans_addresses CHECK ((source_address <> destination_address)),
    CONSTRAINT ck_evm_sweep_native_plans_amount CHECK ((((amount_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (amount_atomic >= (0)::numeric) AND (amount_atomic = trunc(amount_atomic)) AND (amount_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_balance_ceiling CHECK ((((balance_ceiling_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (balance_ceiling_atomic >= (0)::numeric) AND (balance_ceiling_atomic = trunc(balance_ceiling_atomic)) AND (balance_ceiling_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_destination_address_shape CHECK ((((destination_address ~ '^0x[0-9a-f]{40}$'::text) OR (destination_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (destination_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (destination_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (destination_address <> '0x0000000000000000000000000000000000000000'::text) AND (destination_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (destination_address <> '11111111111111111111111111111111'::text) AND (destination_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (destination_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (destination_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT ck_evm_sweep_native_plans_fee_mode CHECK (((fee_mode)::text = ANY (ARRAY[('none'::character varying)::text, ('legacy'::character varying)::text, ('eip1559'::character varying)::text, ('tron_resource'::character varying)::text, ('solana_lamports'::character varying)::text, ('xrpl_drops'::character varying)::text]))),
    CONSTRAINT ck_evm_sweep_native_plans_fee_quote_started_at CHECK (((((fee_mode)::text = 'none'::text) AND (fee_quote_started_at IS NULL)) OR (((fee_mode)::text <> 'none'::text) AND (fee_quote_started_at IS NOT NULL) AND (fee_quote_started_at <= planned_at)))),
    CONSTRAINT ck_evm_sweep_native_plans_fee_shape CHECK (((((fee_mode)::text = 'none'::text) AND ((fee_policy)::text = 'none'::text) AND ((fee_provider)::text = ''::text) AND (fee_policy_digest = ''::text) AND (fee_observed_block_position = 0) AND (fee_observed_block_hash = ''::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic = (0)::numeric)) OR (((fee_mode)::text = 'legacy'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit > 0) AND (legacy_gas_price_atomic > (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic = ((gas_limit)::numeric * legacy_gas_price_atomic))) OR (((fee_mode)::text = 'eip1559'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (gas_limit > 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic > (0)::numeric) AND (max_fee_per_gas_atomic >= max_priority_fee_atomic) AND (maximum_fee_atomic = ((gas_limit)::numeric * max_fee_per_gas_atomic))) OR (((fee_mode)::text = 'tron_resource'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)) OR (((fee_mode)::text = 'solana_lamports'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)) OR (((fee_mode)::text = 'xrpl_drops'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)))),
    CONSTRAINT ck_evm_sweep_native_plans_generation CHECK ((plan_generation > 0)),
    CONSTRAINT ck_evm_sweep_native_plans_legacy_price CHECK ((((legacy_gas_price_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (legacy_gas_price_atomic >= (0)::numeric) AND (legacy_gas_price_atomic = trunc(legacy_gas_price_atomic)) AND (legacy_gas_price_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_max_fee_per_gas CHECK ((((max_fee_per_gas_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (max_fee_per_gas_atomic >= (0)::numeric) AND (max_fee_per_gas_atomic = trunc(max_fee_per_gas_atomic)) AND (max_fee_per_gas_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_maximum_fee CHECK ((((maximum_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (maximum_fee_atomic >= (0)::numeric) AND (maximum_fee_atomic = trunc(maximum_fee_atomic)) AND (maximum_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_minimum CHECK ((((minimum_sweep_amount_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (minimum_sweep_amount_atomic > (0)::numeric) AND (minimum_sweep_amount_atomic = trunc(minimum_sweep_amount_atomic)) AND (minimum_sweep_amount_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_observed_base_fee CHECK ((((fee_observed_base_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (fee_observed_base_fee_atomic >= (0)::numeric) AND (fee_observed_base_fee_atomic = trunc(fee_observed_base_fee_atomic)) AND (fee_observed_base_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_outcome CHECK (((((outcome)::text = 'zero_balance'::text) AND (balance_ceiling_atomic = (0)::numeric) AND ((fee_mode)::text = 'none'::text) AND (amount_atomic = (0)::numeric)) OR (((outcome)::text = 'below_threshold'::text) AND (balance_ceiling_atomic > (0)::numeric) AND (amount_atomic = (0)::numeric)) OR (((outcome)::text = 'native_transfer'::text) AND (balance_ceiling_atomic > (0)::numeric) AND ((fee_mode)::text <> ALL (ARRAY[('none'::character varying)::text, ('solana_lamports'::character varying)::text])) AND (amount_atomic > (0)::numeric) AND (balance_ceiling_atomic = ((retain_amount_atomic + maximum_fee_atomic) + amount_atomic))) OR (((outcome)::text = 'native_transfer'::text) AND (balance_ceiling_atomic > (0)::numeric) AND ((fee_mode)::text = 'solana_lamports'::text) AND (amount_atomic > (0)::numeric) AND (balance_ceiling_atomic = (retain_amount_atomic + amount_atomic))))),
    CONSTRAINT ck_evm_sweep_native_plans_priority_fee CHECK ((((max_priority_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (max_priority_fee_atomic >= (0)::numeric) AND (max_priority_fee_atomic = trunc(max_priority_fee_atomic)) AND (max_priority_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_retain CHECK ((((retain_amount_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (retain_amount_atomic >= (0)::numeric) AND (retain_amount_atomic = trunc(retain_amount_atomic)) AND (retain_amount_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_source_address_shape CHECK ((((source_address ~ '^0x[0-9a-f]{40}$'::text) OR (source_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (source_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (source_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (source_address <> '0x0000000000000000000000000000000000000000'::text) AND (source_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (source_address <> '11111111111111111111111111111111'::text) AND (source_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT evm_sweep_native_plans_eip155_chain_id_check CHECK ((eip155_chain_id > 0)),
    CONSTRAINT evm_sweep_native_plans_fee_observed_block_position_check CHECK ((fee_observed_block_position >= 0)),
    CONSTRAINT evm_sweep_native_plans_fee_policy_check CHECK (((fee_policy)::text = ANY (ARRAY[('none'::character varying)::text, ('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text]))),
    CONSTRAINT evm_sweep_native_plans_gas_limit_check CHECK ((gas_limit >= 0)),
    CONSTRAINT evm_sweep_native_plans_outcome_check CHECK (((outcome)::text = ANY (ARRAY[('zero_balance'::character varying)::text, ('below_threshold'::character varying)::text, ('native_transfer'::character varying)::text]))),
    CONSTRAINT evm_sweep_native_plans_sweep_policy_digest_check CHECK ((btrim(sweep_policy_digest) <> ''::text))
);


ALTER TABLE public.evm_sweep_native_plans OWNER TO fiatless_schema_owner;

--
-- Name: evm_sweep_nonce_allocations; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_nonce_allocations (
    id uuid NOT NULL,
    nonce_state_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    address text NOT NULL,
    evm_sweep_leg_execution_id uuid NOT NULL,
    execution_fencing_token bigint NOT NULL,
    generation bigint DEFAULT 1 NOT NULL,
    nonce numeric,
    allocation_fencing_token bigint NOT NULL,
    allocated_by character varying(255) NOT NULL,
    status character varying(32) DEFAULT 'allocated'::character varying NOT NULL,
    signed_at timestamp(6) with time zone,
    broadcast_at timestamp(6) with time zone,
    terminal_at timestamp(6) with time zone,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_evm_sweep_nonce_allocations_address_shape CHECK ((((address ~ '^0x[0-9a-f]{40}$'::text) OR (address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (address <> '0x0000000000000000000000000000000000000000'::text) AND (address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (address <> '11111111111111111111111111111111'::text) AND (address <> '1nc1nerator11111111111111111111111111111111'::text) AND (address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT ck_evm_sweep_nonce_allocations_lifecycle CHECK (((((status)::text = 'allocated'::text) AND (signed_at IS NULL) AND (broadcast_at IS NULL) AND (terminal_at IS NULL)) OR (((status)::text = 'signed'::text) AND (signed_at IS NOT NULL) AND (broadcast_at IS NULL) AND (terminal_at IS NULL)) OR (((status)::text = 'broadcast'::text) AND (signed_at IS NOT NULL) AND (broadcast_at IS NOT NULL) AND (terminal_at IS NULL)) OR (((status)::text = 'reconciliation_required'::text) AND (signed_at IS NOT NULL) AND (terminal_at IS NULL)) OR (((status)::text = ANY (ARRAY[('confirmed'::character varying)::text, ('replaced'::character varying)::text])) AND (signed_at IS NOT NULL) AND (broadcast_at IS NOT NULL) AND (terminal_at IS NOT NULL)) OR (((status)::text = 'operator_attention'::text) AND (signed_at IS NOT NULL) AND (terminal_at IS NOT NULL)) OR (((status)::text = 'expired_unsent'::text) AND (signed_at IS NOT NULL) AND (terminal_at IS NOT NULL)))),
    CONSTRAINT ck_evm_sweep_nonce_allocations_nonce CHECK (((nonce >= (0)::numeric) AND (trunc(nonce) = nonce) AND (nonce <= '18446744073709551615'::numeric))),
    CONSTRAINT ck_evm_sweep_nonce_allocations_nonce_by_shape CHECK ((((address ~ '^0x[0-9a-f]{40}$'::text) AND (nonce IS NOT NULL)) OR ((address !~ '^0x[0-9a-f]{40}$'::text) AND (nonce IS NULL)))),
    CONSTRAINT evm_sweep_nonce_allocations_allocated_by_check CHECK ((btrim((allocated_by)::text) <> ''::text)),
    CONSTRAINT evm_sweep_nonce_allocations_allocation_fencing_token_check CHECK ((allocation_fencing_token > 0)),
    CONSTRAINT evm_sweep_nonce_allocations_check CHECK (((signed_at IS NULL) OR (signed_at >= created_at))),
    CONSTRAINT evm_sweep_nonce_allocations_check1 CHECK (((broadcast_at IS NULL) OR (broadcast_at >= signed_at))),
    CONSTRAINT evm_sweep_nonce_allocations_check2 CHECK (((terminal_at IS NULL) OR (terminal_at >= COALESCE(broadcast_at, signed_at)))),
    CONSTRAINT evm_sweep_nonce_allocations_check3 CHECK ((updated_at >= created_at)),
    CONSTRAINT evm_sweep_nonce_allocations_execution_fencing_token_check CHECK ((execution_fencing_token > 0)),
    CONSTRAINT evm_sweep_nonce_allocations_generation_check CHECK ((generation > 0)),
    CONSTRAINT evm_sweep_nonce_allocations_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT evm_sweep_nonce_allocations_status_check CHECK (((status)::text = ANY (ARRAY[('allocated'::character varying)::text, ('signed'::character varying)::text, ('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text, ('confirmed'::character varying)::text, ('replaced'::character varying)::text, ('operator_attention'::character varying)::text, ('expired_unsent'::character varying)::text])))
);


ALTER TABLE public.evm_sweep_nonce_allocations OWNER TO fiatless_schema_owner;

--
-- Name: bitcoin_sweep_broadcast_attempts; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.bitcoin_sweep_broadcast_attempts (
    id uuid NOT NULL,
    run_id uuid NOT NULL,
    sweep_intent_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    attempt_token uuid NOT NULL,
    run_fencing_token bigint NOT NULL,
    provider character varying(100) NOT NULL,
    worker_id character varying(255) NOT NULL,
    status character varying(16) DEFAULT 'started'::character varying NOT NULL,
    provider_reference text,
    safe_error_code character varying(100),
    started_at timestamp(6) with time zone DEFAULT clock_timestamp() NOT NULL,
    completed_at timestamp(6) with time zone,
    created_at timestamp(6) with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT bitcoin_sweep_broadcast_attempts_provider_check CHECK ((btrim((provider)::text) <> ''::text)),
    CONSTRAINT bitcoin_sweep_broadcast_attempts_run_fencing_token_check CHECK ((run_fencing_token > 0)),
    CONSTRAINT bitcoin_sweep_broadcast_attempts_status_check CHECK (((status)::text = ANY (ARRAY[('started'::character varying)::text, ('accepted'::character varying)::text, ('rejected'::character varying)::text, ('ambiguous'::character varying)::text]))),
    CONSTRAINT bitcoin_sweep_broadcast_attempts_worker_id_check CHECK ((btrim((worker_id)::text) <> ''::text)),
    CONSTRAINT ck_bitcoin_sweep_broadcast_attempts_completed CHECK (((completed_at IS NULL) OR (completed_at >= started_at))),
    CONSTRAINT ck_bitcoin_sweep_broadcast_attempts_result CHECK (((((status)::text = 'started'::text) AND (completed_at IS NULL) AND (provider_reference IS NULL) AND (safe_error_code IS NULL)) OR (((status)::text = 'accepted'::text) AND (completed_at IS NOT NULL) AND (provider_reference IS NOT NULL) AND (btrim(provider_reference) <> ''::text) AND (safe_error_code IS NULL)) OR (((status)::text = ANY (ARRAY[('rejected'::character varying)::text, ('ambiguous'::character varying)::text])) AND (completed_at IS NOT NULL) AND (safe_error_code IS NOT NULL) AND (btrim((safe_error_code)::text) <> ''::text)))),
    CONSTRAINT ck_bitcoin_sweep_broadcast_attempts_updated CHECK ((updated_at >= created_at))
);


ALTER TABLE public.bitcoin_sweep_broadcast_attempts OWNER TO fiatless_schema_owner;

--
-- Name: bitcoin_sweep_intents; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.bitcoin_sweep_intents (
    id uuid NOT NULL,
    run_id uuid NOT NULL,
    project_id uuid NOT NULL,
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
    lock_time bigint DEFAULT 0 NOT NULL,
    created_at timestamp(6) with time zone DEFAULT clock_timestamp() NOT NULL,
    signed_transaction_bytes bytea,
    signed_transaction_sha256 bytea,
    CONSTRAINT bitcoin_sweep_intents_estimated_vsize_check CHECK (((estimated_vsize > 0) AND (estimated_vsize <= 100000))),
    CONSTRAINT bitcoin_sweep_intents_fee_rate_sat_per_vbyte_check CHECK (((fee_rate_sat_per_vbyte > 0) AND (fee_rate_sat_per_vbyte <= 100000))),
    CONSTRAINT bitcoin_sweep_intents_input_count_check CHECK ((input_count > 0)),
    CONSTRAINT bitcoin_sweep_intents_lock_time_check CHECK (((lock_time >= 0) AND (lock_time <= '4294967295'::bigint))),
    CONSTRAINT bitcoin_sweep_intents_treasury_script_check CHECK ((octet_length(treasury_script) > 0)),
    CONSTRAINT bitcoin_sweep_intents_txid_check CHECK ((txid ~ '^0x[0-9a-f]{64}$'::text)),
    CONSTRAINT ck_bitcoin_sweep_intents_amounts CHECK (((treasury_sat > 0) AND (fee_sat > 0) AND (input_total_sat > 0) AND (input_total_sat <= '2100000000000000'::bigint))),
    CONSTRAINT ck_bitcoin_sweep_intents_balance CHECK ((input_total_sat = (treasury_sat + fee_sat))),
    CONSTRAINT ck_bitcoin_sweep_intents_fee_below_principal CHECK ((fee_sat < treasury_sat)),
    CONSTRAINT ck_bitcoin_sweep_intents_relay_floor CHECK ((fee_sat >= estimated_vsize))
);


ALTER TABLE public.bitcoin_sweep_intents OWNER TO fiatless_schema_owner;

--
-- Name: bitcoin_sweep_runs; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.bitcoin_sweep_runs (
    id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    status character varying(16) DEFAULT 'queued'::character varying NOT NULL,
    reservation_id uuid,
    treasury_address text NOT NULL,
    lease_owner character varying(255),
    lease_acquired_at timestamp(6) with time zone,
    lease_expires_at timestamp(6) with time zone,
    lease_fencing_token bigint DEFAULT 0 NOT NULL,
    attempt_count integer DEFAULT 0 NOT NULL,
    max_attempts integer DEFAULT 20 NOT NULL,
    last_attempt_at timestamp(6) with time zone,
    next_attempt_at timestamp(6) with time zone,
    failure_code character varying(100),
    created_by character varying(255) NOT NULL,
    created_at timestamp(6) with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT bitcoin_sweep_runs_attempt_count_check CHECK ((attempt_count >= 0)),
    CONSTRAINT bitcoin_sweep_runs_created_by_check CHECK ((btrim((created_by)::text) <> ''::text)),
    CONSTRAINT bitcoin_sweep_runs_lease_fencing_token_check CHECK ((lease_fencing_token >= 0)),
    CONSTRAINT bitcoin_sweep_runs_max_attempts_check CHECK ((max_attempts > 0)),
    CONSTRAINT bitcoin_sweep_runs_treasury_address_check CHECK ((btrim(treasury_address) <> ''::text)),
    CONSTRAINT ck_bitcoin_sweep_runs_attempts CHECK ((attempt_count <= max_attempts)),
    CONSTRAINT ck_bitcoin_sweep_runs_failure CHECK (((((status)::text = 'failed'::text) AND (failure_code IS NOT NULL) AND (btrim((failure_code)::text) <> ''::text)) OR (((status)::text <> 'failed'::text) AND (failure_code IS NULL)))),
    CONSTRAINT ck_bitcoin_sweep_runs_lease CHECK (((((status)::text = 'signing'::text) AND (lease_owner IS NOT NULL) AND (btrim((lease_owner)::text) <> ''::text) AND (lease_acquired_at IS NOT NULL) AND (lease_expires_at IS NOT NULL) AND (lease_expires_at > lease_acquired_at) AND (lease_fencing_token > 0) AND (attempt_count > 0) AND (last_attempt_at IS NOT NULL)) OR (((status)::text <> 'signing'::text) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)))),
    CONSTRAINT ck_bitcoin_sweep_runs_reservation_by_status CHECK (((((status)::text = 'queued'::text) AND (reservation_id IS NULL)) OR ((status)::text = 'signing'::text) OR (((status)::text = ANY (ARRAY[('broadcast'::character varying)::text, ('confirmed'::character varying)::text])) AND (reservation_id IS NOT NULL)) OR ((status)::text = 'failed'::text))),
    CONSTRAINT ck_bitcoin_sweep_runs_status CHECK (((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('signing'::character varying)::text, ('broadcast'::character varying)::text, ('confirmed'::character varying)::text, ('failed'::character varying)::text]))),
    CONSTRAINT ck_bitcoin_sweep_runs_updated CHECK ((updated_at >= created_at))
);


ALTER TABLE public.bitcoin_sweep_runs OWNER TO fiatless_schema_owner;

--
-- Name: bitcoin_sweep_transaction_links; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.bitcoin_sweep_transaction_links (
    id uuid NOT NULL,
    run_id uuid NOT NULL,
    sweep_intent_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    tx_hash text NOT NULL,
    address text NOT NULL,
    is_treasury boolean NOT NULL,
    linked_by character varying(255) NOT NULL,
    linked_at timestamp(6) with time zone NOT NULL,
    created_at timestamp(6) with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT bitcoin_sweep_transaction_links_address_check CHECK ((btrim(address) <> ''::text)),
    CONSTRAINT bitcoin_sweep_transaction_links_linked_by_check CHECK ((btrim((linked_by)::text) <> ''::text)),
    CONSTRAINT bitcoin_sweep_transaction_links_tx_hash_check CHECK ((tx_hash ~ '^0x[0-9a-f]{64}$'::text))
);


ALTER TABLE public.bitcoin_sweep_transaction_links OWNER TO fiatless_schema_owner;

--
-- Name: bitcoin_utxo_ingestion_cursors; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.bitcoin_utxo_ingestion_cursors (
    blockchain_id uuid NOT NULL,
    next_position bigint DEFAULT 0 NOT NULL,
    last_run_at timestamp(6) with time zone,
    coins_created bigint DEFAULT 0 NOT NULL,
    coins_spent bigint DEFAULT 0 NOT NULL,
    created_at timestamp(6) with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT clock_timestamp() NOT NULL,
    replay_position bigint DEFAULT 0 NOT NULL,
    CONSTRAINT bitcoin_utxo_ingestion_cursors_coins_created_check CHECK ((coins_created >= 0)),
    CONSTRAINT bitcoin_utxo_ingestion_cursors_coins_spent_check CHECK ((coins_spent >= 0)),
    CONSTRAINT bitcoin_utxo_ingestion_cursors_next_position_check CHECK ((next_position >= 0)),
    CONSTRAINT ck_bitcoin_utxo_cursors_replay CHECK (((replay_position >= 0) AND (replay_position <= next_position)))
);


ALTER TABLE public.bitcoin_utxo_ingestion_cursors OWNER TO fiatless_schema_owner;

--
-- Name: bitcoin_utxo_reservations; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.bitcoin_utxo_reservations (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    project_id uuid NOT NULL,
    withdrawal_id uuid,
    purpose character varying(16) NOT NULL,
    status character varying(16) DEFAULT 'active'::character varying NOT NULL,
    lease_owner character varying(255),
    lease_acquired_at timestamp(6) with time zone,
    lease_expires_at timestamp(6) with time zone,
    lease_fencing_token bigint DEFAULT 0 NOT NULL,
    reserved_amount_sat bigint DEFAULT 0 NOT NULL,
    input_count integer DEFAULT 0 NOT NULL,
    release_reason_code character varying(64),
    released_by character varying(255),
    terminal_at timestamp(6) with time zone,
    created_by character varying(255) NOT NULL,
    created_at timestamp(6) with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT ck_bitcoin_utxo_reservations_amount CHECK (((reserved_amount_sat >= 0) AND (reserved_amount_sat <= '2100000000000000'::bigint))),
    CONSTRAINT ck_bitcoin_utxo_reservations_fencing CHECK ((lease_fencing_token >= 0)),
    CONSTRAINT ck_bitcoin_utxo_reservations_inputs CHECK (((input_count >= 0) AND (((status)::text <> 'active'::text) OR (input_count > 0)) AND ((input_count = 0) = (reserved_amount_sat = 0)))),
    CONSTRAINT ck_bitcoin_utxo_reservations_lease CHECK (((((status)::text = 'active'::text) AND (lease_owner IS NOT NULL) AND (btrim((lease_owner)::text) <> ''::text) AND (lease_acquired_at IS NOT NULL) AND (lease_expires_at IS NOT NULL) AND (lease_expires_at > lease_acquired_at)) OR (((status)::text <> 'active'::text) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)))),
    CONSTRAINT ck_bitcoin_utxo_reservations_purpose CHECK (((purpose)::text = ANY (ARRAY[('withdrawal'::character varying)::text, ('consolidation'::character varying)::text]))),
    CONSTRAINT ck_bitcoin_utxo_reservations_purpose_link CHECK (((((purpose)::text = 'withdrawal'::text) AND (withdrawal_id IS NOT NULL)) OR (((purpose)::text = 'consolidation'::text) AND (withdrawal_id IS NULL)))),
    CONSTRAINT ck_bitcoin_utxo_reservations_status CHECK (((status)::text = ANY (ARRAY[('active'::character varying)::text, ('consumed'::character varying)::text, ('released'::character varying)::text]))),
    CONSTRAINT ck_bitcoin_utxo_reservations_terminal CHECK (((((status)::text = 'active'::text) AND (terminal_at IS NULL) AND (release_reason_code IS NULL) AND (released_by IS NULL)) OR (((status)::text = 'consumed'::text) AND (terminal_at IS NOT NULL) AND (release_reason_code IS NULL) AND (released_by IS NULL)) OR (((status)::text = 'released'::text) AND (terminal_at IS NOT NULL) AND (release_reason_code IS NOT NULL) AND (released_by IS NOT NULL))))
);


ALTER TABLE public.bitcoin_utxo_reservations OWNER TO fiatless_schema_owner;

--
-- Name: bitcoin_utxos; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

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
    status character varying(16) DEFAULT 'available'::character varying NOT NULL,
    reserved_by_reservation_id uuid,
    spent_by_txid text,
    spent_at timestamp(6) with time zone,
    created_at timestamp(6) with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT clock_timestamp() NOT NULL,
    spent_by_reservation_id uuid,
    CONSTRAINT ck_bitcoin_utxos_address CHECK ((btrim(address) <> ''::text)),
    CONSTRAINT ck_bitcoin_utxos_amount CHECK (((amount_sat > 0) AND (amount_sat <= '2100000000000000'::bigint))),
    CONSTRAINT ck_bitcoin_utxos_position CHECK ((observed_position >= 0)),
    CONSTRAINT ck_bitcoin_utxos_reservation_pairing CHECK (((((status)::text = 'reserved'::text) AND (reserved_by_reservation_id IS NOT NULL)) OR (((status)::text <> 'reserved'::text) AND (reserved_by_reservation_id IS NULL)))),
    CONSTRAINT ck_bitcoin_utxos_script CHECK ((octet_length(script_pubkey) > 0)),
    CONSTRAINT ck_bitcoin_utxos_spend_attribution CHECK (((spent_by_reservation_id IS NULL) OR ((status)::text = 'spent'::text))),
    CONSTRAINT ck_bitcoin_utxos_spent_pairing CHECK (((((status)::text = 'spent'::text) AND (spent_by_txid IS NOT NULL) AND (spent_at IS NOT NULL)) OR (((status)::text <> 'spent'::text) AND (spent_by_txid IS NULL) AND (spent_at IS NULL)))),
    CONSTRAINT ck_bitcoin_utxos_spent_txid CHECK (((spent_by_txid IS NULL) OR (spent_by_txid ~ '^0x[0-9a-f]{64}$'::text))),
    CONSTRAINT ck_bitcoin_utxos_status CHECK (((status)::text = ANY (ARRAY[('available'::character varying)::text, ('reserved'::character varying)::text, ('spent'::character varying)::text]))),
    CONSTRAINT ck_bitcoin_utxos_txid CHECK (((txid ~ '^0x[0-9a-f]{64}$'::text) AND (txid <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text))),
    CONSTRAINT ck_bitcoin_utxos_vout CHECK ((vout >= 0))
);


ALTER TABLE public.bitcoin_utxos OWNER TO fiatless_schema_owner;

--
-- Name: evm_sweep_balance_observations; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_balance_observations (
    id uuid NOT NULL,
    evm_sweep_item_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    checkpoint_id uuid NOT NULL,
    checkpoint_version bigint NOT NULL,
    confirmation_policy_id uuid NOT NULL,
    confirmation_policy_version bigint CONSTRAINT evm_sweep_balance_observati_confirmation_policy_versio_not_null NOT NULL,
    block_id uuid NOT NULL,
    block_position bigint NOT NULL,
    block_hash text NOT NULL,
    source_address text NOT NULL,
    eip155_chain_id bigint,
    provider character varying(100) NOT NULL,
    confirmed_effects_balance_atomic numeric CONSTRAINT evm_sweep_balance_observati_confirmed_effects_balance__not_null NOT NULL,
    node_balance_atomic numeric NOT NULL,
    observed_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_evm_sweep_balance_observations_source_address_shape CHECK ((((source_address ~ '^0x[0-9a-f]{40}$'::text) OR (source_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (source_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (source_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (source_address <> '0x0000000000000000000000000000000000000000'::text) AND (source_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (source_address <> '11111111111111111111111111111111'::text) AND (source_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT evm_sweep_balance_observatio_confirmed_effects_balance_at_check CHECK ((((confirmed_effects_balance_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (confirmed_effects_balance_atomic >= (0)::numeric) AND (confirmed_effects_balance_atomic = trunc(confirmed_effects_balance_atomic)) AND (confirmed_effects_balance_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT evm_sweep_balance_observation_confirmation_policy_version_check CHECK ((confirmation_policy_version > 0)),
    CONSTRAINT evm_sweep_balance_observations_block_hash_check CHECK (((block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text))),
    CONSTRAINT evm_sweep_balance_observations_block_position_check CHECK ((block_position >= 0)),
    CONSTRAINT evm_sweep_balance_observations_checkpoint_version_check CHECK ((checkpoint_version > 0)),
    CONSTRAINT evm_sweep_balance_observations_eip155_chain_id_check CHECK ((eip155_chain_id > 0)),
    CONSTRAINT evm_sweep_balance_observations_node_balance_atomic_check CHECK ((((node_balance_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (node_balance_atomic >= (0)::numeric) AND (node_balance_atomic = trunc(node_balance_atomic)) AND (node_balance_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT evm_sweep_balance_observations_provider_check CHECK (((provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text))
);


ALTER TABLE public.evm_sweep_balance_observations OWNER TO fiatless_schema_owner;

--
-- Name: evm_sweep_broadcast_attempts; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_broadcast_attempts (
    id uuid NOT NULL,
    signed_transaction_intent_id uuid CONSTRAINT evm_sweep_broadcast_attempt_signed_transaction_intent__not_null NOT NULL,
    evm_sweep_leg_execution_id uuid CONSTRAINT evm_sweep_broadcast_attempt_evm_sweep_leg_execution_id_not_null NOT NULL,
    blockchain_id uuid NOT NULL,
    attempt_number integer NOT NULL,
    attempt_token uuid NOT NULL,
    execution_fencing_token bigint NOT NULL,
    reconciliation_case_id uuid,
    reconciliation_fencing_token bigint,
    provider character varying(100) NOT NULL,
    worker_id character varying(255) NOT NULL,
    status character varying(16) DEFAULT 'started'::character varying NOT NULL,
    safe_context jsonb DEFAULT '{}'::jsonb NOT NULL,
    started_at timestamp(6) with time zone NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    provider_reference text,
    safe_error_code character varying(100),
    completed_at timestamp(6) with time zone,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_evm_sweep_broadcast_attempts_completed_at CHECK (((completed_at IS NULL) OR (completed_at >= started_at))),
    CONSTRAINT ck_evm_sweep_broadcast_attempts_reconciliation CHECK ((((reconciliation_case_id IS NULL) AND (reconciliation_fencing_token IS NULL)) OR ((reconciliation_case_id IS NOT NULL) AND (reconciliation_fencing_token IS NOT NULL) AND (reconciliation_fencing_token > 0)))),
    CONSTRAINT ck_evm_sweep_broadcast_attempts_result CHECK (((((status)::text = 'started'::text) AND (completed_at IS NULL) AND (provider_reference IS NULL) AND (safe_error_code IS NULL)) OR (((status)::text = 'accepted'::text) AND (completed_at IS NOT NULL) AND ((provider_reference ~ '^0x[0-9a-f]{64}$'::text) OR (provider_reference ~ '^0x[0-9a-f]{128}$'::text)) AND (safe_error_code IS NULL)) OR (((status)::text = ANY (ARRAY[('rejected'::character varying)::text, ('ambiguous'::character varying)::text])) AND (completed_at IS NOT NULL) AND (provider_reference IS NULL) AND ((safe_error_code)::text ~ '^[a-z][a-z0-9_]{0,99}$'::text)))),
    CONSTRAINT ck_evm_sweep_broadcast_attempts_status CHECK (((status)::text = ANY (ARRAY[('started'::character varying)::text, ('accepted'::character varying)::text, ('rejected'::character varying)::text, ('ambiguous'::character varying)::text]))),
    CONSTRAINT ck_evm_sweep_broadcast_attempts_updated_at CHECK (((updated_at >= created_at) AND (updated_at >= started_at) AND ((completed_at IS NULL) OR (updated_at >= completed_at)))),
    CONSTRAINT evm_sweep_broadcast_attempts_attempt_number_check CHECK ((attempt_number > 0)),
    CONSTRAINT evm_sweep_broadcast_attempts_check CHECK ((started_at >= (created_at - '00:10:00'::interval))),
    CONSTRAINT evm_sweep_broadcast_attempts_execution_fencing_token_check CHECK ((execution_fencing_token > 0)),
    CONSTRAINT evm_sweep_broadcast_attempts_provider_check CHECK ((btrim((provider)::text) <> ''::text)),
    CONSTRAINT evm_sweep_broadcast_attempts_safe_context_check CHECK ((jsonb_typeof(safe_context) = 'object'::text)),
    CONSTRAINT evm_sweep_broadcast_attempts_worker_id_check CHECK ((btrim((worker_id)::text) <> ''::text))
);


ALTER TABLE public.evm_sweep_broadcast_attempts OWNER TO fiatless_schema_owner;

--
-- Name: evm_sweep_canonical_reorg_account_fences; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_canonical_reorg_account_fences (
    case_id uuid NOT NULL,
    project_asset_account_id uuid CONSTRAINT evm_sweep_canonical_reorg_acc_project_asset_account_id_not_null NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid CONSTRAINT evm_sweep_canonical_reorg_account_fence_chain_asset_id_not_null NOT NULL,
    purpose character varying(16) NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT evm_sweep_canonical_reorg_account_fences_purpose_check CHECK (((purpose)::text = ANY (ARRAY[('principal'::character varying)::text, ('network_fee'::character varying)::text])))
);


ALTER TABLE public.evm_sweep_canonical_reorg_account_fences OWNER TO fiatless_schema_owner;

--
-- Name: evm_sweep_canonical_reorg_cases; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_canonical_reorg_cases (
    id uuid NOT NULL,
    evm_sweep_leg_execution_id uuid CONSTRAINT evm_sweep_canonical_reorg_c_evm_sweep_leg_execution_id_not_null NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    signed_transaction_intent_id uuid CONSTRAINT evm_sweep_canonical_reorg_c_signed_transaction_intent__not_null NOT NULL,
    transaction_link_id uuid NOT NULL,
    fee_reservation_id uuid NOT NULL,
    generation bigint NOT NULL,
    status character varying(32) DEFAULT 'open'::character varying NOT NULL,
    tx_hash text NOT NULL,
    source_address text NOT NULL,
    destination_address text NOT NULL,
    former_execution_status character varying(32) CONSTRAINT evm_sweep_canonical_reorg_case_former_execution_status_not_null NOT NULL,
    former_transaction_state character varying(16) CONSTRAINT evm_sweep_canonical_reorg_cas_former_transaction_state_not_null NOT NULL,
    former_inclusion_block_id uuid CONSTRAINT evm_sweep_canonical_reorg_ca_former_inclusion_block_id_not_null NOT NULL,
    former_inclusion_position bigint CONSTRAINT evm_sweep_canonical_reorg_ca_former_inclusion_position_not_null NOT NULL,
    former_inclusion_block_hash text CONSTRAINT evm_sweep_canonical_reorg_c_former_inclusion_block_has_not_null NOT NULL,
    reason_code character varying(100) DEFAULT 'canonical_chain_reorg'::character varying NOT NULL,
    attention_reason_code character varying(100),
    audit_event_id uuid,
    detected_by character varying(255) NOT NULL,
    detected_at timestamp(6) with time zone NOT NULL,
    reappeared_at timestamp(6) with time zone,
    operator_attention_at timestamp(6) with time zone,
    resolved_at timestamp(6) with time zone,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_evm_sweep_canonical_reorg_case_lifecycle CHECK (((((status)::text = 'open'::text) AND (reappeared_at IS NULL) AND (operator_attention_at IS NULL) AND (resolved_at IS NULL) AND (attention_reason_code IS NULL)) OR (((status)::text = 'reappeared'::text) AND (reappeared_at IS NOT NULL) AND (operator_attention_at IS NULL) AND (resolved_at IS NULL) AND (attention_reason_code IS NULL)) OR (((status)::text = 'operator_attention'::text) AND (operator_attention_at IS NOT NULL) AND (resolved_at IS NULL) AND (attention_reason_code IS NOT NULL)) OR (((status)::text = 'resolved'::text) AND (resolved_at IS NOT NULL) AND (reappeared_at IS NOT NULL) AND (operator_attention_at IS NULL) AND (attention_reason_code IS NULL)))),
    CONSTRAINT ck_evm_sweep_canonical_reorg_cases_destination_address_shape CHECK ((((destination_address ~ '^0x[0-9a-f]{40}$'::text) OR (destination_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (destination_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (destination_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (destination_address <> '0x0000000000000000000000000000000000000000'::text) AND (destination_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (destination_address <> '11111111111111111111111111111111'::text) AND (destination_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (destination_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (destination_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text) AND (destination_address <> source_address))),
    CONSTRAINT ck_evm_sweep_canonical_reorg_cases_source_address_shape CHECK ((((source_address ~ '^0x[0-9a-f]{40}$'::text) OR (source_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (source_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (source_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (source_address <> '0x0000000000000000000000000000000000000000'::text) AND (source_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (source_address <> '11111111111111111111111111111111'::text) AND (source_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT evm_sweep_canonical_reorg_cas_former_inclusion_block_hash_check CHECK ((btrim(former_inclusion_block_hash) <> ''::text)),
    CONSTRAINT evm_sweep_canonical_reorg_cases_attention_reason_code_check CHECK (((attention_reason_code IS NULL) OR ((attention_reason_code)::text ~ '^[a-z][a-z0-9_]{0,99}$'::text))),
    CONSTRAINT evm_sweep_canonical_reorg_cases_check1 CHECK ((detected_at >= (created_at - '00:10:00'::interval))),
    CONSTRAINT evm_sweep_canonical_reorg_cases_check2 CHECK (((reappeared_at IS NULL) OR (reappeared_at >= detected_at))),
    CONSTRAINT evm_sweep_canonical_reorg_cases_check3 CHECK (((operator_attention_at IS NULL) OR (operator_attention_at >= detected_at))),
    CONSTRAINT evm_sweep_canonical_reorg_cases_check4 CHECK (((resolved_at IS NULL) OR (resolved_at >= detected_at))),
    CONSTRAINT evm_sweep_canonical_reorg_cases_check5 CHECK (((resolved_at IS NULL) OR (reappeared_at IS NULL) OR (resolved_at >= reappeared_at))),
    CONSTRAINT evm_sweep_canonical_reorg_cases_check6 CHECK ((updated_at >= created_at)),
    CONSTRAINT evm_sweep_canonical_reorg_cases_detected_by_check CHECK ((btrim((detected_by)::text) <> ''::text)),
    CONSTRAINT evm_sweep_canonical_reorg_cases_former_execution_status_check CHECK (((former_execution_status)::text = 'settled'::text)),
    CONSTRAINT evm_sweep_canonical_reorg_cases_former_inclusion_position_check CHECK ((former_inclusion_position >= 0)),
    CONSTRAINT evm_sweep_canonical_reorg_cases_former_transaction_state_check CHECK (((former_transaction_state)::text = ANY (ARRAY[('detected'::character varying)::text, ('confirming'::character varying)::text, ('confirmed'::character varying)::text]))),
    CONSTRAINT evm_sweep_canonical_reorg_cases_generation_check CHECK ((generation > 0)),
    CONSTRAINT evm_sweep_canonical_reorg_cases_reason_code_check CHECK (((reason_code)::text = 'canonical_chain_reorg'::text)),
    CONSTRAINT evm_sweep_canonical_reorg_cases_status_check CHECK (((status)::text = ANY (ARRAY[('open'::character varying)::text, ('reappeared'::character varying)::text, ('operator_attention'::character varying)::text, ('resolved'::character varying)::text]))),
    CONSTRAINT evm_sweep_canonical_reorg_cases_tx_hash_check CHECK (((tx_hash ~ '^0x[0-9a-f]{64}$'::text) OR (tx_hash ~ '^0x[0-9a-f]{128}$'::text)))
);


ALTER TABLE public.evm_sweep_canonical_reorg_cases OWNER TO fiatless_schema_owner;

--
-- Name: evm_sweep_erc20_balance_observations; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_erc20_balance_observations (
    id uuid NOT NULL,
    evm_sweep_item_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    token_chain_asset_id uuid CONSTRAINT evm_sweep_erc20_balance_observati_token_chain_asset_id_not_null NOT NULL,
    native_chain_asset_id uuid CONSTRAINT evm_sweep_erc20_balance_observat_native_chain_asset_id_not_null NOT NULL,
    checkpoint_id uuid NOT NULL,
    checkpoint_version bigint CONSTRAINT evm_sweep_erc20_balance_observation_checkpoint_version_not_null NOT NULL,
    confirmation_policy_id uuid CONSTRAINT evm_sweep_erc20_balance_observa_confirmation_policy_id_not_null NOT NULL,
    confirmation_policy_version bigint CONSTRAINT evm_sweep_erc20_balance_obs_confirmation_policy_versio_not_null NOT NULL,
    block_id uuid NOT NULL,
    block_position bigint NOT NULL,
    block_hash text NOT NULL,
    source_address text NOT NULL,
    token_contract_address text CONSTRAINT evm_sweep_erc20_balance_observa_token_contract_address_not_null NOT NULL,
    eip155_chain_id bigint,
    provider character varying(100) NOT NULL,
    confirmed_effects_token_balance_atomic numeric CONSTRAINT evm_sweep_erc20_balance_obs_confirmed_effects_token_ba_not_null NOT NULL,
    node_token_balance_atomic numeric CONSTRAINT evm_sweep_erc20_balance_obse_node_token_balance_atomic_not_null NOT NULL,
    confirmed_effects_native_balance_atomic numeric CONSTRAINT evm_sweep_erc20_balance_obs_confirmed_effects_native_b_not_null NOT NULL,
    node_native_balance_atomic numeric CONSTRAINT evm_sweep_erc20_balance_obs_node_native_balance_atomic_not_null NOT NULL,
    observed_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_evm_sweep_erc20_balance_observations_source_address_shape CHECK ((((source_address ~ '^0x[0-9a-f]{40}$'::text) OR (source_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (source_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (source_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (source_address <> '0x0000000000000000000000000000000000000000'::text) AND (source_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (source_address <> '11111111111111111111111111111111'::text) AND (source_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT ck_evm_sweep_erc20_balance_observations_token_contract_address_ CHECK ((((token_contract_address ~ '^0x[0-9a-f]{40}$'::text) OR (token_contract_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (token_contract_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (token_contract_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (token_contract_address <> '0x0000000000000000000000000000000000000000'::text) AND (token_contract_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (token_contract_address <> '11111111111111111111111111111111'::text) AND (token_contract_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (token_contract_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (token_contract_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT ck_evm_sweep_erc20_observations_assets CHECK ((token_chain_asset_id <> native_chain_asset_id)),
    CONSTRAINT ck_evm_sweep_erc20_observations_confirmed_native CHECK ((((confirmed_effects_native_balance_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (confirmed_effects_native_balance_atomic >= (0)::numeric) AND (confirmed_effects_native_balance_atomic = trunc(confirmed_effects_native_balance_atomic)) AND (confirmed_effects_native_balance_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_observations_confirmed_token CHECK ((((confirmed_effects_token_balance_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (confirmed_effects_token_balance_atomic >= (0)::numeric) AND (confirmed_effects_token_balance_atomic = trunc(confirmed_effects_token_balance_atomic)) AND (confirmed_effects_token_balance_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_observations_node_native CHECK ((((node_native_balance_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (node_native_balance_atomic >= (0)::numeric) AND (node_native_balance_atomic = trunc(node_native_balance_atomic)) AND (node_native_balance_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_observations_node_token CHECK ((((node_token_balance_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (node_token_balance_atomic >= (0)::numeric) AND (node_token_balance_atomic = trunc(node_token_balance_atomic)) AND (node_token_balance_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT evm_sweep_erc20_balance_obser_confirmation_policy_version_check CHECK ((confirmation_policy_version > 0)),
    CONSTRAINT evm_sweep_erc20_balance_observations_block_hash_check CHECK (((block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text))),
    CONSTRAINT evm_sweep_erc20_balance_observations_block_position_check CHECK ((block_position >= 0)),
    CONSTRAINT evm_sweep_erc20_balance_observations_checkpoint_version_check CHECK ((checkpoint_version > 0)),
    CONSTRAINT evm_sweep_erc20_balance_observations_eip155_chain_id_check CHECK ((eip155_chain_id > 0)),
    CONSTRAINT evm_sweep_erc20_balance_observations_provider_check CHECK (((provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text))
);


ALTER TABLE public.evm_sweep_erc20_balance_observations OWNER TO fiatless_schema_owner;

--
-- Name: evm_sweep_erc20_plans; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_erc20_plans (
    id uuid NOT NULL,
    evm_sweep_item_id uuid NOT NULL,
    erc20_balance_observation_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    token_chain_asset_id uuid NOT NULL,
    native_chain_asset_id uuid NOT NULL,
    token_contract_address text NOT NULL,
    source_address text NOT NULL,
    treasury_address text NOT NULL,
    eip155_chain_id bigint,
    sweep_policy_digest text NOT NULL,
    token_balance_ceiling_atomic numeric NOT NULL,
    native_balance_ceiling_atomic numeric NOT NULL,
    minimum_sweep_amount_atomic numeric NOT NULL,
    retain_amount_atomic numeric NOT NULL,
    token_amount_atomic numeric NOT NULL,
    fee_policy character varying(16) NOT NULL,
    fee_policy_digest text NOT NULL,
    outcome character varying(32) NOT NULL,
    aggregate_maximum_fee_atomic numeric NOT NULL,
    planned_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    plan_generation bigint NOT NULL,
    fee_quote_started_at timestamp(6) with time zone,
    CONSTRAINT ck_evm_sweep_erc20_plans_addresses CHECK ((source_address <> treasury_address)),
    CONSTRAINT ck_evm_sweep_erc20_plans_aggregate_fee CHECK ((((aggregate_maximum_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (aggregate_maximum_fee_atomic >= (0)::numeric) AND (aggregate_maximum_fee_atomic = trunc(aggregate_maximum_fee_atomic)) AND (aggregate_maximum_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_plans_assets CHECK ((token_chain_asset_id <> native_chain_asset_id)),
    CONSTRAINT ck_evm_sweep_erc20_plans_fee_quote_started_at CHECK (((((fee_policy)::text = 'none'::text) AND (fee_quote_started_at IS NULL)) OR (((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_quote_started_at IS NOT NULL) AND (fee_quote_started_at <= planned_at)))),
    CONSTRAINT ck_evm_sweep_erc20_plans_generation CHECK ((plan_generation > 0)),
    CONSTRAINT ck_evm_sweep_erc20_plans_minimum CHECK ((((minimum_sweep_amount_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (minimum_sweep_amount_atomic > (0)::numeric) AND (minimum_sweep_amount_atomic = trunc(minimum_sweep_amount_atomic)) AND (minimum_sweep_amount_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_plans_native_ceiling CHECK ((((native_balance_ceiling_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (native_balance_ceiling_atomic >= (0)::numeric) AND (native_balance_ceiling_atomic = trunc(native_balance_ceiling_atomic)) AND (native_balance_ceiling_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_plans_outcome CHECK (((((outcome)::text = 'zero_balance'::text) AND (token_balance_ceiling_atomic = (0)::numeric) AND (token_amount_atomic = (0)::numeric) AND ((fee_policy)::text = 'none'::text) AND (fee_policy_digest = ''::text) AND (aggregate_maximum_fee_atomic = (0)::numeric)) OR (((outcome)::text = 'below_threshold'::text) AND (token_balance_ceiling_atomic > (0)::numeric) AND (token_amount_atomic = (0)::numeric) AND ((fee_policy)::text = 'none'::text) AND (fee_policy_digest = ''::text) AND (aggregate_maximum_fee_atomic = (0)::numeric)) OR (((outcome)::text = 'token_transfer'::text) AND (token_balance_ceiling_atomic > (0)::numeric) AND (token_amount_atomic > (0)::numeric) AND (token_balance_ceiling_atomic = (retain_amount_atomic + token_amount_atomic)) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND (aggregate_maximum_fee_atomic > (0)::numeric)))),
    CONSTRAINT ck_evm_sweep_erc20_plans_retain CHECK ((((retain_amount_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (retain_amount_atomic >= (0)::numeric) AND (retain_amount_atomic = trunc(retain_amount_atomic)) AND (retain_amount_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_plans_source_address_shape CHECK ((((source_address ~ '^0x[0-9a-f]{40}$'::text) OR (source_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (source_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (source_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (source_address <> '0x0000000000000000000000000000000000000000'::text) AND (source_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (source_address <> '11111111111111111111111111111111'::text) AND (source_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT ck_evm_sweep_erc20_plans_token_amount CHECK ((((token_amount_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (token_amount_atomic >= (0)::numeric) AND (token_amount_atomic = trunc(token_amount_atomic)) AND (token_amount_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_plans_token_ceiling CHECK ((((token_balance_ceiling_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (token_balance_ceiling_atomic >= (0)::numeric) AND (token_balance_ceiling_atomic = trunc(token_balance_ceiling_atomic)) AND (token_balance_ceiling_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_plans_token_contract_address_shape CHECK ((((token_contract_address ~ '^0x[0-9a-f]{40}$'::text) OR (token_contract_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (token_contract_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (token_contract_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (token_contract_address <> '0x0000000000000000000000000000000000000000'::text) AND (token_contract_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (token_contract_address <> '11111111111111111111111111111111'::text) AND (token_contract_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (token_contract_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (token_contract_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT ck_evm_sweep_erc20_plans_treasury_address_shape CHECK ((((treasury_address ~ '^0x[0-9a-f]{40}$'::text) OR (treasury_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (treasury_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (treasury_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (treasury_address <> '0x0000000000000000000000000000000000000000'::text) AND (treasury_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (treasury_address <> '11111111111111111111111111111111'::text) AND (treasury_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (treasury_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (treasury_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT evm_sweep_erc20_plans_eip155_chain_id_check CHECK ((eip155_chain_id > 0)),
    CONSTRAINT evm_sweep_erc20_plans_fee_policy_check CHECK (((fee_policy)::text = ANY (ARRAY[('none'::character varying)::text, ('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text]))),
    CONSTRAINT evm_sweep_erc20_plans_outcome_check CHECK (((outcome)::text = ANY (ARRAY[('zero_balance'::character varying)::text, ('below_threshold'::character varying)::text, ('token_transfer'::character varying)::text]))),
    CONSTRAINT evm_sweep_erc20_plans_sweep_policy_digest_check CHECK ((btrim(sweep_policy_digest) <> ''::text))
);


ALTER TABLE public.evm_sweep_erc20_plans OWNER TO fiatless_schema_owner;

--
-- Name: evm_sweep_fee_settlements; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_fee_settlements (
    id uuid NOT NULL,
    fee_reservation_id uuid NOT NULL,
    evm_sweep_leg_execution_id uuid NOT NULL,
    project_asset_posting_id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    amount numeric NOT NULL,
    settled_by character varying(255) NOT NULL,
    settled_at timestamp(6) with time zone NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT evm_sweep_fee_settlements_amount_check CHECK ((amount >= (0)::numeric)),
    CONSTRAINT evm_sweep_fee_settlements_check CHECK ((settled_at >= (created_at - '00:10:00'::interval))),
    CONSTRAINT evm_sweep_fee_settlements_settled_by_check CHECK ((btrim((settled_by)::text) <> ''::text))
);


ALTER TABLE public.evm_sweep_fee_settlements OWNER TO fiatless_schema_owner;

--
-- Name: evm_sweep_items; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_items (
    id uuid NOT NULL,
    session_id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    deposit_wallet_id uuid NOT NULL,
    source_address text NOT NULL,
    derivation_path text NOT NULL,
    status character varying(32) DEFAULT 'queued'::character varying NOT NULL,
    skip_reason_code character varying(100),
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    attempt_count integer DEFAULT 0 NOT NULL,
    max_attempts integer DEFAULT 5 NOT NULL,
    last_attempt_at timestamp(6) with time zone,
    failure_code character varying(100),
    CONSTRAINT ck_evm_sweep_items_attempt_evidence CHECK ((((attempt_count = 0) AND (last_attempt_at IS NULL) AND (failure_code IS NULL)) OR ((attempt_count > 0) AND (last_attempt_at IS NOT NULL) AND (failure_code IS NOT NULL) AND (btrim((failure_code)::text) <> ''::text) AND (last_attempt_at >= created_at)))),
    CONSTRAINT ck_evm_sweep_items_attempts CHECK ((attempt_count <= max_attempts)),
    CONSTRAINT ck_evm_sweep_items_skip CHECK (((((status)::text = 'skipped'::text) AND (skip_reason_code IS NOT NULL) AND (btrim((skip_reason_code)::text) <> ''::text)) OR (((status)::text <> 'skipped'::text) AND (skip_reason_code IS NULL)))),
    CONSTRAINT ck_evm_sweep_items_source_address_shape CHECK ((((source_address ~ '^0x[0-9a-f]{40}$'::text) OR (source_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (source_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (source_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (source_address <> '0x0000000000000000000000000000000000000000'::text) AND (source_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (source_address <> '11111111111111111111111111111111'::text) AND (source_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT ck_evm_sweep_items_updated CHECK ((updated_at >= created_at)),
    CONSTRAINT evm_sweep_items_attempt_count_check CHECK ((attempt_count >= 0)),
    CONSTRAINT evm_sweep_items_derivation_path_check CHECK ((btrim(derivation_path) <> ''::text)),
    CONSTRAINT evm_sweep_items_max_attempts_check CHECK ((max_attempts > 0)),
    CONSTRAINT evm_sweep_items_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT evm_sweep_items_status_check CHECK (((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('reserved'::character varying)::text, ('settled'::character varying)::text, ('skipped'::character varying)::text, ('cancelled'::character varying)::text])))
);


ALTER TABLE public.evm_sweep_items OWNER TO fiatless_schema_owner;

--
-- Name: evm_sweep_reconciliation_cases; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_reconciliation_cases (
    id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    evm_sweep_leg_execution_id uuid CONSTRAINT evm_sweep_reconciliation_ca_evm_sweep_leg_execution_id_not_null NOT NULL,
    signed_transaction_intent_id uuid CONSTRAINT evm_sweep_reconciliation_ca_signed_transaction_intent__not_null NOT NULL,
    broadcast_attempt_id uuid NOT NULL,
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
    created_by character varying(255) NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    resolution_code character varying(100),
    resolution_actor_id character varying(255),
    resolved_at timestamp(6) with time zone,
    CONSTRAINT ck_evm_sweep_reconciliation_attempts CHECK ((attempt_count <= max_attempts)),
    CONSTRAINT ck_evm_sweep_reconciliation_attention CHECK (((((status)::text = 'operator_attention'::text) AND (attention_reason_code IS NOT NULL) AND (btrim((attention_reason_code)::text) <> ''::text) AND (attention_requested_at IS NOT NULL) AND (next_attempt_at IS NULL)) OR (((status)::text <> 'operator_attention'::text) AND (attention_reason_code IS NULL) AND (attention_requested_at IS NULL)))),
    CONSTRAINT ck_evm_sweep_reconciliation_error CHECK ((((last_safe_error_code IS NULL) AND (last_error_at IS NULL)) OR (((last_safe_error_code)::text ~ '^[a-z][a-z0-9_]{0,99}$'::text) AND (last_error_at IS NOT NULL)))),
    CONSTRAINT ck_evm_sweep_reconciliation_lease CHECK (((((status)::text = 'running'::text) AND (lease_owner IS NOT NULL) AND (btrim((lease_owner)::text) <> ''::text) AND (lease_acquired_at IS NOT NULL) AND (lease_expires_at IS NOT NULL) AND (lease_expires_at > lease_acquired_at) AND (lease_fencing_token > 0) AND (attempt_count > 0) AND (last_attempt_at IS NOT NULL)) OR (((status)::text <> 'running'::text) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)))),
    CONSTRAINT ck_evm_sweep_reconciliation_queue CHECK (((((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('retry'::character varying)::text])) AND (next_attempt_at IS NOT NULL)) OR (((status)::text <> ALL (ARRAY[('pending'::character varying)::text, ('retry'::character varying)::text])) AND (next_attempt_at IS NULL)))),
    CONSTRAINT ck_evm_sweep_reconciliation_resolution CHECK (((((status)::text = 'resolved'::text) AND ((resolution_code)::text = ANY (ARRAY[('observed_exact_transaction'::character varying)::text, ('rebroadcast_accepted'::character varying)::text])) AND (resolution_actor_id IS NOT NULL) AND (btrim((resolution_actor_id)::text) <> ''::text) AND (resolved_at IS NOT NULL)) OR (((status)::text <> 'resolved'::text) AND (resolution_code IS NULL) AND (resolution_actor_id IS NULL) AND (resolved_at IS NULL)))),
    CONSTRAINT ck_evm_sweep_reconciliation_resolved_at CHECK (((resolved_at IS NULL) OR (resolved_at >= created_at))),
    CONSTRAINT ck_evm_sweep_reconciliation_status CHECK (((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('running'::character varying)::text, ('retry'::character varying)::text, ('operator_attention'::character varying)::text, ('resolved'::character varying)::text]))),
    CONSTRAINT evm_sweep_reconciliation_cases_attempt_count_check CHECK ((attempt_count >= 0)),
    CONSTRAINT evm_sweep_reconciliation_cases_check CHECK (((last_attempt_at IS NULL) OR (last_attempt_at >= created_at))),
    CONSTRAINT evm_sweep_reconciliation_cases_check1 CHECK (((last_error_at IS NULL) OR (last_error_at >= created_at))),
    CONSTRAINT evm_sweep_reconciliation_cases_check2 CHECK (((attention_requested_at IS NULL) OR (attention_requested_at >= created_at))),
    CONSTRAINT evm_sweep_reconciliation_cases_check3 CHECK ((updated_at >= created_at)),
    CONSTRAINT evm_sweep_reconciliation_cases_created_by_check CHECK ((btrim((created_by)::text) <> ''::text)),
    CONSTRAINT evm_sweep_reconciliation_cases_generation_check CHECK ((generation > 0)),
    CONSTRAINT evm_sweep_reconciliation_cases_lease_fencing_token_check CHECK ((lease_fencing_token >= 0)),
    CONSTRAINT evm_sweep_reconciliation_cases_max_attempts_check CHECK ((max_attempts > 0)),
    CONSTRAINT evm_sweep_reconciliation_cases_reason_code_check CHECK ((btrim((reason_code)::text) <> ''::text)),
    CONSTRAINT evm_sweep_reconciliation_cases_safe_context_check CHECK ((jsonb_typeof(safe_context) = 'object'::text))
);


ALTER TABLE public.evm_sweep_reconciliation_cases OWNER TO fiatless_schema_owner;

--
-- Name: evm_sweep_sessions; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_sessions (
    id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    request_token uuid NOT NULL,
    allowlist_revision bigint NOT NULL,
    sweep_policy_digest text NOT NULL,
    treasury_address text NOT NULL,
    planning_cutoff_at timestamp(6) with time zone NOT NULL,
    planning_cursor uuid,
    status character varying(32) DEFAULT 'queued'::character varying NOT NULL,
    lease_owner character varying(255),
    lease_acquired_at timestamp(6) with time zone,
    lease_expires_at timestamp(6) with time zone,
    lease_fencing_token bigint DEFAULT 0 NOT NULL,
    attempt_count integer DEFAULT 0 NOT NULL,
    max_attempts integer DEFAULT 20 NOT NULL,
    last_attempt_at timestamp(6) with time zone,
    failure_code character varying(100),
    created_by character varying(255) NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    cancelled_by character varying(255),
    cancel_reason_code character varying(100),
    cancelled_at timestamp(6) with time zone,
    completed_at timestamp(6) with time zone,
    CONSTRAINT ck_evm_sweep_sessions_attempts CHECK ((attempt_count <= max_attempts)),
    CONSTRAINT ck_evm_sweep_sessions_cancellation CHECK (((((status)::text = 'cancelled'::text) AND (cancelled_by IS NOT NULL) AND (btrim((cancelled_by)::text) <> ''::text) AND ((cancel_reason_code)::text = 'cancelled_before_sign'::text) AND (cancelled_at IS NOT NULL) AND (cancelled_at >= created_at) AND (updated_at >= cancelled_at) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)) OR (((status)::text <> 'cancelled'::text) AND (cancelled_by IS NULL) AND (cancel_reason_code IS NULL) AND (cancelled_at IS NULL)))),
    CONSTRAINT ck_evm_sweep_sessions_completion CHECK (((completed_at IS NULL) OR (((status)::text = 'planned'::text) AND (completed_at >= created_at) AND (updated_at >= completed_at)))),
    CONSTRAINT ck_evm_sweep_sessions_cutoff CHECK ((planning_cutoff_at <= created_at)),
    CONSTRAINT ck_evm_sweep_sessions_failure CHECK (((((status)::text = 'failed'::text) AND (failure_code IS NOT NULL) AND (btrim((failure_code)::text) <> ''::text)) OR (((status)::text <> 'failed'::text) AND (failure_code IS NULL)))),
    CONSTRAINT ck_evm_sweep_sessions_lease CHECK (((((status)::text = 'planning'::text) AND (lease_owner IS NOT NULL) AND (btrim((lease_owner)::text) <> ''::text) AND (lease_acquired_at IS NOT NULL) AND (lease_expires_at IS NOT NULL) AND (lease_expires_at > lease_acquired_at) AND (lease_fencing_token > 0) AND (attempt_count > 0) AND (last_attempt_at IS NOT NULL)) OR (((status)::text <> 'planning'::text) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)))),
    CONSTRAINT ck_evm_sweep_sessions_treasury_address_shape CHECK ((((treasury_address ~ '^0x[0-9a-f]{40}$'::text) OR (treasury_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (treasury_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (treasury_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (treasury_address <> '0x0000000000000000000000000000000000000000'::text) AND (treasury_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (treasury_address <> '11111111111111111111111111111111'::text) AND (treasury_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (treasury_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (treasury_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT ck_evm_sweep_sessions_updated CHECK ((updated_at >= created_at)),
    CONSTRAINT evm_sweep_sessions_allowlist_revision_check CHECK ((allowlist_revision > 0)),
    CONSTRAINT evm_sweep_sessions_attempt_count_check CHECK ((attempt_count >= 0)),
    CONSTRAINT evm_sweep_sessions_created_by_check CHECK ((btrim((created_by)::text) <> ''::text)),
    CONSTRAINT evm_sweep_sessions_lease_fencing_token_check CHECK ((lease_fencing_token >= 0)),
    CONSTRAINT evm_sweep_sessions_max_attempts_check CHECK ((max_attempts > 0)),
    CONSTRAINT evm_sweep_sessions_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT evm_sweep_sessions_status_check CHECK (((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('planning'::character varying)::text, ('planned'::character varying)::text, ('failed'::character varying)::text, ('cancelled'::character varying)::text]))),
    CONSTRAINT evm_sweep_sessions_sweep_policy_digest_check CHECK ((btrim(sweep_policy_digest) <> ''::text))
);


ALTER TABLE public.evm_sweep_sessions OWNER TO fiatless_schema_owner;

--
-- Name: evm_sweep_signed_transaction_intents; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_signed_transaction_intents (
    id uuid NOT NULL,
    evm_sweep_leg_execution_id uuid CONSTRAINT evm_sweep_signed_transactio_evm_sweep_leg_execution_id_not_null NOT NULL,
    evm_sweep_nonce_allocation_id uuid CONSTRAINT evm_sweep_signed_transactio_evm_sweep_nonce_allocation_not_null NOT NULL,
    evm_sweep_item_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    signing_generation bigint CONSTRAINT evm_sweep_signed_transaction_intent_signing_generation_not_null NOT NULL,
    execution_fencing_token bigint CONSTRAINT evm_sweep_signed_transaction_i_execution_fencing_token_not_null NOT NULL,
    protocol character varying(16) NOT NULL,
    protocol_identity jsonb NOT NULL,
    tx_hash text NOT NULL,
    signed_transaction_bytes bytea CONSTRAINT evm_sweep_signed_transaction__signed_transaction_bytes_not_null NOT NULL,
    signed_transaction_sha256 bytea CONSTRAINT evm_sweep_signed_transaction_signed_transaction_sha256_not_null NOT NULL,
    serializer character varying(64) NOT NULL,
    signer_key_reference character varying(512) CONSTRAINT evm_sweep_signed_transaction_inte_signer_key_reference_not_null NOT NULL,
    signer_key_version character varying(255) CONSTRAINT evm_sweep_signed_transaction_intent_signer_key_version_not_null NOT NULL,
    signed_by character varying(255) NOT NULL,
    signed_at timestamp(6) with time zone NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_evm_sweep_signed_intents_protocol CHECK (((protocol)::text = ANY (ARRAY[('evm'::character varying)::text, ('tron'::character varying)::text, ('solana'::character varying)::text, ('xrpl'::character varying)::text]))),
    CONSTRAINT evm_sweep_signed_transaction_in_signed_transaction_sha256_check CHECK ((octet_length(signed_transaction_sha256) = 32)),
    CONSTRAINT evm_sweep_signed_transaction_int_signed_transaction_bytes_check CHECK (((octet_length(signed_transaction_bytes) >= 1) AND (octet_length(signed_transaction_bytes) <= 1048576))),
    CONSTRAINT evm_sweep_signed_transaction_inte_execution_fencing_token_check CHECK ((execution_fencing_token > 0)),
    CONSTRAINT evm_sweep_signed_transaction_intents_check CHECK ((signed_at >= (created_at - '00:10:00'::interval))),
    CONSTRAINT evm_sweep_signed_transaction_intents_protocol_identity_check CHECK ((jsonb_typeof(protocol_identity) = 'object'::text)),
    CONSTRAINT evm_sweep_signed_transaction_intents_serializer_check CHECK ((btrim((serializer)::text) <> ''::text)),
    CONSTRAINT evm_sweep_signed_transaction_intents_signed_by_check CHECK ((btrim((signed_by)::text) <> ''::text)),
    CONSTRAINT evm_sweep_signed_transaction_intents_signer_key_reference_check CHECK ((btrim((signer_key_reference)::text) <> ''::text)),
    CONSTRAINT evm_sweep_signed_transaction_intents_signer_key_version_check CHECK ((btrim((signer_key_version)::text) <> ''::text)),
    CONSTRAINT evm_sweep_signed_transaction_intents_signing_generation_check CHECK ((signing_generation > 0)),
    CONSTRAINT evm_sweep_signed_transaction_intents_tx_hash_check CHECK (((tx_hash ~ '^0x[0-9a-f]{64}$'::text) OR (tx_hash ~ '^0x[0-9a-f]{128}$'::text)))
);


ALTER TABLE public.evm_sweep_signed_transaction_intents OWNER TO fiatless_schema_owner;

--
-- Name: evm_sweep_transaction_links; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.evm_sweep_transaction_links (
    id uuid NOT NULL,
    evm_sweep_leg_execution_id uuid NOT NULL,
    signed_transaction_intent_id uuid CONSTRAINT evm_sweep_transaction_links_signed_transaction_intent__not_null NOT NULL,
    chain_transaction_id uuid NOT NULL,
    project_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    tx_hash text NOT NULL,
    source_address text NOT NULL,
    destination_address text NOT NULL,
    linked_by character varying(255) NOT NULL,
    linked_at timestamp(6) with time zone NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_evm_sweep_transaction_links_destination_address_shape CHECK ((((destination_address ~ '^0x[0-9a-f]{40}$'::text) OR (destination_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (destination_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (destination_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (destination_address <> '0x0000000000000000000000000000000000000000'::text) AND (destination_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (destination_address <> '11111111111111111111111111111111'::text) AND (destination_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (destination_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (destination_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text) AND (destination_address <> source_address))),
    CONSTRAINT ck_evm_sweep_transaction_links_source_address_shape CHECK ((((source_address ~ '^0x[0-9a-f]{40}$'::text) OR (source_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (source_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (source_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (source_address <> '0x0000000000000000000000000000000000000000'::text) AND (source_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (source_address <> '11111111111111111111111111111111'::text) AND (source_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT evm_sweep_transaction_links_check1 CHECK ((linked_at >= (created_at - '00:10:00'::interval))),
    CONSTRAINT evm_sweep_transaction_links_linked_by_check CHECK ((btrim((linked_by)::text) <> ''::text)),
    CONSTRAINT evm_sweep_transaction_links_tx_hash_check CHECK (((tx_hash ~ '^0x[0-9a-f]{64}$'::text) OR (tx_hash ~ '^0x[0-9a-f]{128}$'::text)))
);


ALTER TABLE public.evm_sweep_transaction_links OWNER TO fiatless_schema_owner;

--
-- Name: solana_sweep_transaction_intents; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.solana_sweep_transaction_intents (
    signed_transaction_intent_id uuid CONSTRAINT solana_sweep_transaction_in_signed_transaction_intent__not_null NOT NULL,
    evm_sweep_leg_execution_id uuid CONSTRAINT solana_sweep_transaction_in_evm_sweep_leg_execution_id_not_null NOT NULL,
    blockchain_id uuid NOT NULL,
    recent_blockhash text NOT NULL,
    last_valid_block_height bigint CONSTRAINT solana_sweep_transaction_inten_last_valid_block_height_not_null NOT NULL,
    fee_payer_address text NOT NULL,
    transaction_hash text NOT NULL,
    maximum_fee_lamports bigint NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT solana_sweep_transaction_intents_fee_payer_address_check CHECK (((fee_payer_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) AND (fee_payer_address <> '11111111111111111111111111111111'::text) AND (fee_payer_address <> '1nc1nerator11111111111111111111111111111111'::text))),
    CONSTRAINT solana_sweep_transaction_intents_last_valid_block_height_check CHECK ((last_valid_block_height > 0)),
    CONSTRAINT solana_sweep_transaction_intents_maximum_fee_lamports_check CHECK ((maximum_fee_lamports > 0)),
    CONSTRAINT solana_sweep_transaction_intents_recent_blockhash_check CHECK ((recent_blockhash ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$'::text)),
    CONSTRAINT solana_sweep_transaction_intents_transaction_hash_check CHECK (((transaction_hash ~ '^0x[0-9a-f]{128}$'::text) AND (transaction_hash <> ('0x'::text || repeat('0'::text, 128)))))
);


ALTER TABLE public.solana_sweep_transaction_intents OWNER TO fiatless_schema_owner;

--
-- Name: sweeping_sessions; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.sweeping_sessions (
    id uuid NOT NULL,
    wallet_meta_id uuid NOT NULL,
    token_id uuid NOT NULL,
    min_amount_threshold numeric(38,18) NOT NULL,
    status character varying(50) DEFAULT 'PENDING'::character varying NOT NULL,
    meta jsonb,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);


ALTER TABLE public.sweeping_sessions OWNER TO fiatless_schema_owner;

--
-- Name: sweeps; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.sweeps (
    transaction_id uuid NOT NULL,
    sweeping_session_id uuid NOT NULL,
    error_message text,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);


ALTER TABLE public.sweeps OWNER TO fiatless_schema_owner;

--
-- Name: tron_sweep_transaction_intents; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.tron_sweep_transaction_intents (
    signed_transaction_intent_id uuid CONSTRAINT tron_sweep_transaction_inte_signed_transaction_intent__not_null NOT NULL,
    evm_sweep_leg_execution_id uuid CONSTRAINT tron_sweep_transaction_inte_evm_sweep_leg_execution_id_not_null NOT NULL,
    blockchain_id uuid NOT NULL,
    ref_block_number bigint NOT NULL,
    ref_block_bytes bytea NOT NULL,
    ref_block_hash bytea NOT NULL,
    transaction_timestamp timestamp(6) with time zone NOT NULL,
    expiration timestamp(6) with time zone NOT NULL,
    transaction_hash text NOT NULL,
    fee_limit_sun bigint NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_tron_sweep_transaction_intents_window CHECK (((expiration > transaction_timestamp) AND (expiration <= (transaction_timestamp + '24:00:00'::interval)))),
    CONSTRAINT tron_sweep_transaction_intents_check CHECK ((transaction_timestamp >= (created_at - '00:10:00'::interval))),
    CONSTRAINT tron_sweep_transaction_intents_fee_limit_sun_check CHECK ((fee_limit_sun >= 0)),
    CONSTRAINT tron_sweep_transaction_intents_ref_block_bytes_check CHECK ((octet_length(ref_block_bytes) = 2)),
    CONSTRAINT tron_sweep_transaction_intents_ref_block_hash_check CHECK ((octet_length(ref_block_hash) = 8)),
    CONSTRAINT tron_sweep_transaction_intents_ref_block_number_check CHECK ((ref_block_number >= 0)),
    CONSTRAINT tron_sweep_transaction_intents_transaction_hash_check CHECK (((transaction_hash ~ '^0x[0-9a-f]{64}$'::text) AND (transaction_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text)))
);


ALTER TABLE public.tron_sweep_transaction_intents OWNER TO fiatless_schema_owner;

--
-- Name: utxos; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.utxos (
    id uuid NOT NULL,
    transaction_id uuid NOT NULL,
    vout integer NOT NULL,
    scriptpubkeybytes bytea NOT NULL,
    address character varying(255) NOT NULL,
    amount numeric(38,18) NOT NULL,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);


ALTER TABLE public.utxos OWNER TO fiatless_schema_owner;

--
-- Name: xrpl_sweep_account_reserves; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.xrpl_sweep_account_reserves (
    balance_observation_id uuid NOT NULL,
    evm_sweep_item_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    account_address text NOT NULL,
    xrp_balance_drops bigint NOT NULL,
    owner_count integer NOT NULL,
    reserve_base_drops bigint NOT NULL,
    reserve_increment_drops bigint NOT NULL,
    reserve_drops bigint GENERATED ALWAYS AS ((reserve_base_drops + ((owner_count)::bigint * reserve_increment_drops))) STORED NOT NULL,
    observed_ledger bigint NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT xrpl_sweep_account_reserves_account_address_check CHECK (((account_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text) AND (account_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (account_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT xrpl_sweep_account_reserves_observed_ledger_check CHECK (((observed_ledger > 0) AND (observed_ledger <= '4294967295'::bigint))),
    CONSTRAINT xrpl_sweep_account_reserves_owner_count_check CHECK (((owner_count >= 0) AND (owner_count <= '4294967295'::bigint))),
    CONSTRAINT xrpl_sweep_account_reserves_reserve_base_drops_check CHECK ((reserve_base_drops > 0)),
    CONSTRAINT xrpl_sweep_account_reserves_reserve_increment_drops_check CHECK ((reserve_increment_drops > 0)),
    CONSTRAINT xrpl_sweep_account_reserves_xrp_balance_drops_check CHECK (((xrp_balance_drops >= 0) AND (xrp_balance_drops <= '100000000000000000'::bigint)))
);


ALTER TABLE public.xrpl_sweep_account_reserves OWNER TO fiatless_schema_owner;

--
-- Name: xrpl_sweep_transaction_intents; Type: TABLE; Schema: public; Owner: fiatless_schema_owner
--

CREATE TABLE public.xrpl_sweep_transaction_intents (
    signed_transaction_intent_id uuid CONSTRAINT xrpl_sweep_transaction_inte_signed_transaction_intent__not_null NOT NULL,
    evm_sweep_leg_execution_id uuid CONSTRAINT xrpl_sweep_transaction_inte_evm_sweep_leg_execution_id_not_null NOT NULL,
    blockchain_id uuid NOT NULL,
    source_address text NOT NULL,
    account_sequence bigint NOT NULL,
    signed_at_ledger bigint NOT NULL,
    last_ledger_sequence bigint NOT NULL,
    fee_drops bigint NOT NULL,
    transaction_hash text NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_xrpl_sweep_transaction_intents_window CHECK ((last_ledger_sequence > signed_at_ledger)),
    CONSTRAINT xrpl_sweep_transaction_intents_account_sequence_check CHECK (((account_sequence > 0) AND (account_sequence <= '4294967295'::bigint))),
    CONSTRAINT xrpl_sweep_transaction_intents_fee_drops_check CHECK ((fee_drops > 0)),
    CONSTRAINT xrpl_sweep_transaction_intents_last_ledger_sequence_check CHECK (((last_ledger_sequence > 0) AND (last_ledger_sequence <= '4294967295'::bigint))),
    CONSTRAINT xrpl_sweep_transaction_intents_signed_at_ledger_check CHECK (((signed_at_ledger > 0) AND (signed_at_ledger <= '4294967295'::bigint))),
    CONSTRAINT xrpl_sweep_transaction_intents_source_address_check CHECK (((source_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT xrpl_sweep_transaction_intents_transaction_hash_check CHECK (((transaction_hash ~ '^0x[0-9a-f]{64}$'::text) AND (transaction_hash <> ('0x'::text || repeat('0'::text, 64)))))
);


ALTER TABLE public.xrpl_sweep_transaction_intents OWNER TO fiatless_schema_owner;

--
-- Name: idx_bitcoin_sweep_broadcast_attempts_started; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_bitcoin_sweep_broadcast_attempts_started ON public.bitcoin_sweep_broadcast_attempts USING btree (started_at, id) WHERE ((status)::text = 'started'::text);

--
-- Name: idx_bitcoin_sweep_intents_reservation; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_bitcoin_sweep_intents_reservation ON public.bitcoin_sweep_intents USING btree (reservation_id);

--
-- Name: idx_bitcoin_sweep_intents_run; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_bitcoin_sweep_intents_run ON public.bitcoin_sweep_intents USING btree (run_id, created_at DESC);

--
-- Name: idx_bitcoin_sweep_runs_claim; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_bitcoin_sweep_runs_claim ON public.bitcoin_sweep_runs USING btree (blockchain_id, status, next_attempt_at);

--
-- Name: idx_bitcoin_sweep_transaction_links_run; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_bitcoin_sweep_transaction_links_run ON public.bitcoin_sweep_transaction_links USING btree (run_id);

--
-- Name: idx_bitcoin_utxo_reservations_claim; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_bitcoin_utxo_reservations_claim ON public.bitcoin_utxo_reservations USING btree (blockchain_id, status, lease_expires_at);

--
-- Name: idx_bitcoin_utxos_address; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_bitcoin_utxos_address ON public.bitcoin_utxos USING btree (blockchain_id, address, status);

--
-- Name: idx_bitcoin_utxos_reservation; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_bitcoin_utxos_reservation ON public.bitcoin_utxos USING btree (reserved_by_reservation_id) WHERE (reserved_by_reservation_id IS NOT NULL);

--
-- Name: idx_bitcoin_utxos_selectable; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_bitcoin_utxos_selectable ON public.bitcoin_utxos USING btree (blockchain_id, status, amount_sat DESC, id) WHERE ((status)::text = 'available'::text);

--
-- Name: idx_bitcoin_utxos_spent_reservation; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_bitcoin_utxos_spent_reservation ON public.bitcoin_utxos USING btree (spent_by_reservation_id) WHERE (spent_by_reservation_id IS NOT NULL);

--
-- Name: idx_evm_sweep_balance_observations_item; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_balance_observations_item ON public.evm_sweep_balance_observations USING btree (evm_sweep_item_id, observed_at DESC);

--
-- Name: idx_evm_sweep_broadcast_attempts_started; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_broadcast_attempts_started ON public.evm_sweep_broadcast_attempts USING btree (started_at, id) WHERE ((status)::text = 'started'::text);

--
-- Name: idx_evm_sweep_canonical_reorg_account_fences_owner; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_canonical_reorg_account_fences_owner ON public.evm_sweep_canonical_reorg_account_fences USING btree (project_asset_account_id, case_id, purpose);

--
-- Name: idx_evm_sweep_canonical_reorg_cases_open; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_canonical_reorg_cases_open ON public.evm_sweep_canonical_reorg_cases USING btree (status, detected_at, id) WHERE ((status)::text <> 'resolved'::text);

--
-- Name: idx_evm_sweep_canonical_reorg_cases_transaction; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_canonical_reorg_cases_transaction ON public.evm_sweep_canonical_reorg_cases USING btree (chain_transaction_id, generation);

--
-- Name: idx_evm_sweep_erc20_observations_item; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_erc20_observations_item ON public.evm_sweep_erc20_balance_observations USING btree (evm_sweep_item_id, observed_at DESC);

--
-- Name: idx_evm_sweep_erc20_plans_observation; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_erc20_plans_observation ON public.evm_sweep_erc20_plans USING btree (erc20_balance_observation_id, planned_at DESC);

--
-- Name: idx_evm_sweep_fee_reservations_account_active; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_fee_reservations_account_active ON public.evm_sweep_fee_reservations USING btree (project_asset_account_id, created_at, id) WHERE ((status)::text = 'active'::text);

--
-- Name: idx_evm_sweep_fee_settlements_reservation; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_fee_settlements_reservation ON public.evm_sweep_fee_settlements USING btree (fee_reservation_id);

--
-- Name: idx_evm_sweep_items_session; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_items_session ON public.evm_sweep_items USING btree (session_id, status, id);

--
-- Name: idx_evm_sweep_leg_executions_claim; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_leg_executions_claim ON public.evm_sweep_leg_executions USING btree (blockchain_id, status, lease_expires_at, created_at, id) WHERE ((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('signing'::character varying)::text]));

--
-- Name: idx_evm_sweep_native_plans_observation; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_native_plans_observation ON public.evm_sweep_native_plans USING btree (balance_observation_id, planned_at DESC);

--
-- Name: idx_evm_sweep_nonce_allocations_reconciliation; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_nonce_allocations_reconciliation ON public.evm_sweep_nonce_allocations USING btree (updated_at, id) WHERE ((status)::text = ANY (ARRAY[('reconciliation_required'::character varying)::text, ('operator_attention'::character varying)::text]));

--
-- Name: idx_evm_sweep_reconciliation_attention; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_reconciliation_attention ON public.evm_sweep_reconciliation_cases USING btree (attention_requested_at, id) WHERE ((status)::text = 'operator_attention'::text);

--
-- Name: idx_evm_sweep_reconciliation_expired_lease; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_reconciliation_expired_lease ON public.evm_sweep_reconciliation_cases USING btree (lease_expires_at, id) WHERE ((status)::text = 'running'::text);

--
-- Name: idx_evm_sweep_reconciliation_ready; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_reconciliation_ready ON public.evm_sweep_reconciliation_cases USING btree (next_attempt_at, created_at, id) WHERE ((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('retry'::character varying)::text]));

--
-- Name: idx_evm_sweep_sessions_claim; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_sessions_claim ON public.evm_sweep_sessions USING btree (blockchain_id, status, lease_expires_at, created_at, id) WHERE ((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('planning'::character varying)::text]));

--
-- Name: idx_evm_sweep_sessions_project; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_evm_sweep_sessions_project ON public.evm_sweep_sessions USING btree (project_id, status, blockchain_id, chain_asset_id);

--
-- Name: idx_solana_sweep_transaction_intents_horizon; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_solana_sweep_transaction_intents_horizon ON public.solana_sweep_transaction_intents USING btree (blockchain_id, last_valid_block_height);

--
-- Name: idx_tron_sweep_transaction_intents_expiration; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_tron_sweep_transaction_intents_expiration ON public.tron_sweep_transaction_intents USING btree (blockchain_id, expiration);

--
-- Name: idx_xrpl_sweep_account_reserves_account; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_xrpl_sweep_account_reserves_account ON public.xrpl_sweep_account_reserves USING btree (blockchain_id, account_address);

--
-- Name: idx_xrpl_sweep_transaction_intents_window; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE INDEX idx_xrpl_sweep_transaction_intents_window ON public.xrpl_sweep_transaction_intents USING btree (blockchain_id, last_ledger_sequence);

--
-- Name: uq_bitcoin_sweep_runs_in_flight; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_bitcoin_sweep_runs_in_flight ON public.bitcoin_sweep_runs USING btree (blockchain_id) WHERE ((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('signing'::character varying)::text, ('broadcast'::character varying)::text]));

--
-- Name: uq_bitcoin_sweep_runs_reservation; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_bitcoin_sweep_runs_reservation ON public.bitcoin_sweep_runs USING btree (reservation_id) WHERE (reservation_id IS NOT NULL);

--
-- Name: uq_bitcoin_sweep_transaction_links_treasury; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_bitcoin_sweep_transaction_links_treasury ON public.bitcoin_sweep_transaction_links USING btree (chain_transaction_id, blockchain_id) WHERE is_treasury;

--
-- Name: uq_bitcoin_utxo_reservations_active_withdrawal; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_bitcoin_utxo_reservations_active_withdrawal ON public.bitcoin_utxo_reservations USING btree (withdrawal_id) WHERE (((status)::text = 'active'::text) AND (withdrawal_id IS NOT NULL));

--
-- Name: uq_bitcoin_utxos_outpoint; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_bitcoin_utxos_outpoint ON public.bitcoin_utxos USING btree (blockchain_id, txid, vout);

--
-- Name: uq_evm_sweep_broadcast_attempts_initial; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_evm_sweep_broadcast_attempts_initial ON public.evm_sweep_broadcast_attempts USING btree (signed_transaction_intent_id) WHERE (reconciliation_case_id IS NULL);

--
-- Name: uq_evm_sweep_broadcast_attempts_reconciliation_fence; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_evm_sweep_broadcast_attempts_reconciliation_fence ON public.evm_sweep_broadcast_attempts USING btree (reconciliation_case_id, reconciliation_fencing_token) WHERE (reconciliation_case_id IS NOT NULL);

--
-- Name: uq_evm_sweep_canonical_reorg_case_current; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_evm_sweep_canonical_reorg_case_current ON public.evm_sweep_canonical_reorg_cases USING btree (evm_sweep_leg_execution_id) WHERE ((status)::text <> 'resolved'::text);

--
-- Name: uq_evm_sweep_items_active_lane; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_evm_sweep_items_active_lane ON public.evm_sweep_items USING btree (blockchain_id, chain_asset_id, source_address) WHERE ((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('reserved'::character varying)::text]));

--
-- Name: uq_evm_sweep_nonce_allocations_one_nonterminal; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_evm_sweep_nonce_allocations_one_nonterminal ON public.evm_sweep_nonce_allocations USING btree (nonce_state_id) WHERE ((status)::text = ANY (ARRAY[('allocated'::character varying)::text, ('signed'::character varying)::text, ('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text, ('operator_attention'::character varying)::text]));

--
-- Name: uq_evm_sweep_sessions_active_asset; Type: INDEX; Schema: public; Owner: fiatless_schema_owner
--

CREATE UNIQUE INDEX uq_evm_sweep_sessions_active_asset ON public.evm_sweep_sessions USING btree (project_id, blockchain_id, chain_asset_id) WHERE (((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('planning'::character varying)::text, ('planned'::character varying)::text])) AND (completed_at IS NULL));

COMMIT;
