BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback: version 195's catalog, from its own definitions. A dropped column comes back last in its table, as ADD
-- COLUMN puts it, filled for rows a test's rollback keeps from what stayed: the evidence guard, the previous head's,
-- refuses any other. Each fill runs with its table's own triggers off: no guard, notice or outbox should see it.
DO $evidence$
DECLARE
    relation text;
    occupied boolean;
    witness text := NULL;
BEGIN
    FOR relation IN
        SELECT c.relname
          FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public'
           AND c.relkind = 'r'
           AND c.relname <> 'schema_migrations'
         ORDER BY c.relname
    LOOP
        IF relation = 'admin_roles' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE name <> %L OR permissions <> %L::jsonb)',
                relation, 'security_admin', '["*"]') INTO occupied;
        ELSE
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I)', relation)
              INTO occupied;
        END IF;
        IF occupied THEN
            witness := relation;
            EXIT;
        END IF;
    END LOOP;

    IF witness IS NOT NULL THEN
        RAISE EXCEPTION
            'refusing to roll back the v1 baseline: public.% still holds rows', witness
            USING ERRCODE = '55000',
                  HINT = 'Export the data first, or repair forward with a new migration.';
    END IF;
END;
$evidence$;

ALTER TABLE public.webhook_endpoints ADD COLUMN created_by character varying(255);
ALTER TABLE public.webhook_endpoints DISABLE TRIGGER USER;
UPDATE public.webhook_endpoints AS endpoint
   SET created_by = COALESCE((SELECT substr(audit.actor_id, length('operator:') + 1) FROM public.audit_events AS audit
                               WHERE audit.action = 'webhook_endpoint.register' AND audit.target_type = 'webhook_endpoint'
                                 AND audit.target_id = endpoint.id::text AND audit.actor_id LIKE 'operator:_%'
                               ORDER BY audit.occurred_at LIMIT 1), 'unknown');
ALTER TABLE public.webhook_endpoints ENABLE TRIGGER USER;
ALTER TABLE public.webhook_endpoints
    ALTER COLUMN created_by SET NOT NULL,
    ADD CONSTRAINT webhook_endpoints_created_by_check CHECK ((btrim((created_by)::text) <> ''::text));

CREATE OR REPLACE FUNCTION public.protect_webhook_endpoint()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog'
AS $function$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'webhook endpoints cannot be deleted; disable them instead'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.url IS DISTINCT FROM OLD.url OR
       NEW.created_by IS DISTINCT FROM OLD.created_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'webhook endpoint identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'disabled' AND NEW.status <> 'disabled' THEN
        RAISE EXCEPTION 'a disabled webhook endpoint stays disabled; register a new URL instead'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.secret_version < OLD.secret_version THEN
        RAISE EXCEPTION 'webhook endpoint secret version cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'webhook endpoint updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

ALTER TABLE public.webhook_deliveries
    DROP CONSTRAINT ck_webhook_deliveries_lease,
    DROP CONSTRAINT ck_webhook_deliveries_result,
    ADD COLUMN lease_owner character varying(255),
    ADD COLUMN lease_acquired_at timestamp(6) with time zone,
    ADD COLUMN delivered_at timestamp(6) with time zone;
ALTER TABLE public.webhook_deliveries DISABLE TRIGGER USER;
UPDATE public.webhook_deliveries
   SET lease_owner = CASE WHEN status = 'delivering' THEN 'rollback' END,
       lease_acquired_at = CASE WHEN status = 'delivering' THEN last_attempt_at END,
       delivered_at = CASE WHEN status = 'delivered' THEN terminal_at END
 WHERE status IN ('delivering', 'delivered');
ALTER TABLE public.webhook_deliveries ENABLE TRIGGER USER;
ALTER TABLE public.webhook_deliveries
    ADD CONSTRAINT ck_webhook_deliveries_lease CHECK (((((status)::text = 'delivering'::text) AND (lease_owner IS NOT NULL) AND (btrim((lease_owner)::text) <> ''::text) AND (lease_acquired_at IS NOT NULL) AND (lease_expires_at IS NOT NULL) AND (lease_expires_at > lease_acquired_at) AND (lease_fencing_token > 0) AND (attempt_count > 0)) OR (((status)::text <> 'delivering'::text) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)))),
    ADD CONSTRAINT ck_webhook_deliveries_result CHECK (((((status)::text = 'delivered'::text) AND (delivered_at IS NOT NULL) AND (terminal_at IS NOT NULL) AND (last_status_code IS NOT NULL)) OR (((status)::text = ANY (ARRAY[('failed'::character varying)::text, ('superseded'::character varying)::text])) AND (delivered_at IS NULL) AND (terminal_at IS NOT NULL)) OR (((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('delivering'::character varying)::text])) AND (delivered_at IS NULL) AND (terminal_at IS NULL))));

CREATE OR REPLACE FUNCTION public.validate_new_webhook_delivery()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    endpoint_status TEXT;
BEGIN
    IF NEW.status <> 'pending' OR NEW.attempt_count <> 0 OR
       NEW.next_attempt_at IS NULL OR NEW.lease_owner IS NOT NULL OR
       NEW.lease_fencing_token <> 0 OR NEW.delivered_at IS NOT NULL OR
       NEW.terminal_at IS NOT NULL THEN
        RAISE EXCEPTION 'new webhook delivery must start pending and unclaimed'
            USING ERRCODE = '23514';
    END IF;
    PERFORM 1
      FROM public.outbox_events WHERE id = NEW.outbox_event_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'webhook delivery must name an outbox event that exists'
            USING ERRCODE = '23514';
    END IF;
    SELECT status INTO endpoint_status
      FROM public.webhook_endpoints
     WHERE id = NEW.webhook_endpoint_id;
    IF NOT FOUND OR endpoint_status <> 'active' THEN
        RAISE EXCEPTION 'webhook delivery requires an active endpoint'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

ALTER TABLE public.idempotency_keys
    DROP CONSTRAINT ck_idempotency_keys_state,
    ADD COLUMN request_hash_algorithm character varying(32) DEFAULT 'sha256'::character varying NOT NULL,
    ADD COLUMN status character varying(16),
    ADD COLUMN resource_type character varying(100),
    ADD COLUMN completed_at timestamp(6) with time zone,
    ADD COLUMN updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL;
ALTER TABLE public.idempotency_keys DISABLE TRIGGER USER;
UPDATE public.idempotency_keys
   SET status = CASE WHEN response_status IS NULL THEN 'processing' ELSE 'completed' END,
       resource_type = CASE WHEN resource_id IS NOT NULL THEN
                            CASE WHEN operation = 'POST /api/v1/wallets' THEN 'deposit_wallet' ELSE 'withdrawal' END END,
       completed_at = CASE WHEN response_status IS NOT NULL THEN created_at END,
       updated_at = created_at;
ALTER TABLE public.idempotency_keys ENABLE TRIGGER USER;
ALTER TABLE public.idempotency_keys
    ALTER COLUMN status SET NOT NULL,
    ADD CONSTRAINT ck_idempotency_keys_resource CHECK ((((resource_type IS NULL) AND (resource_id IS NULL)) OR ((resource_type IS NOT NULL) AND (btrim((resource_type)::text) <> ''::text) AND (resource_id IS NOT NULL)))),
    ADD CONSTRAINT ck_idempotency_keys_state CHECK (((((status)::text = 'processing'::text) AND (completed_at IS NULL) AND (response_status IS NULL) AND (response_headers IS NULL) AND (response_body IS NULL)) OR (((status)::text = 'completed'::text) AND (completed_at IS NOT NULL) AND ((response_status >= 200) AND (response_status <= 399)) AND (response_headers IS NOT NULL) AND (response_body IS NOT NULL)) OR (((status)::text = 'failed'::text) AND (completed_at IS NOT NULL) AND ((response_status >= 400) AND (response_status <= 599)) AND (response_headers IS NOT NULL) AND (response_body IS NOT NULL)))),
    ADD CONSTRAINT idempotency_keys_check CHECK (((completed_at IS NULL) OR (completed_at >= created_at))),
    ADD CONSTRAINT idempotency_keys_check2 CHECK ((updated_at >= created_at)),
    ADD CONSTRAINT idempotency_keys_request_hash_algorithm_check CHECK ((btrim((request_hash_algorithm)::text) <> ''::text)),
    ADD CONSTRAINT idempotency_keys_status_check CHECK (((status)::text = ANY (ARRAY[('processing'::character varying)::text, ('completed'::character varying)::text, ('failed'::character varying)::text])));
CREATE INDEX idx_idempotency_keys_processing ON public.idempotency_keys USING btree (created_at, id) WHERE ((status)::text = 'processing'::text);

CREATE OR REPLACE FUNCTION public.protect_idempotency_key_identity()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.idempotency_key IS DISTINCT FROM OLD.idempotency_key OR
       NEW.operation IS DISTINCT FROM OLD.operation OR
       NEW.request_hash IS DISTINCT FROM OLD.request_hash OR
       NEW.request_hash_algorithm IS DISTINCT FROM OLD.request_hash_algorithm OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'idempotency claim identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status IN ('completed', 'failed') AND (
       NEW.status IS DISTINCT FROM OLD.status OR
       NEW.resource_type IS DISTINCT FROM OLD.resource_type OR
       NEW.resource_id IS DISTINCT FROM OLD.resource_id OR
       NEW.response_status IS DISTINCT FROM OLD.response_status OR
       NEW.response_headers IS DISTINCT FROM OLD.response_headers OR
       NEW.response_body IS DISTINCT FROM OLD.response_body OR
       NEW.completed_at IS DISTINCT FROM OLD.completed_at) THEN
        RAISE EXCEPTION 'terminal idempotency response snapshot is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.purge_network_data(target_network uuid, forget_custody boolean)
 RETURNS jsonb
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'pg_catalog', 'public'
 SET lock_timeout TO '10s'
AS $function$
DECLARE
    pending jsonb := '{}';
    removed jsonb := '{}';
    switched text[] := '{}';
    progressed boolean;
    gone bigint;
    entry record;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM public.blockchains WHERE id = target_network) THEN
        RAISE EXCEPTION 'no network %', target_network USING ERRCODE = '55000', CONSTRAINT = 'start_over_no_network';
    END IF;
    FOR entry IN SELECT * FROM public.network_data_relations() LOOP
        EXECUTE format('LOCK TABLE public.%I IN SHARE ROW EXCLUSIVE MODE', entry.relation);
        pending := pending || jsonb_build_object(entry.relation, entry.predicate);
    END LOOP;
    IF EXISTS (SELECT 1 FROM public.withdrawals
                WHERE blockchain_id = target_network AND status NOT IN ('confirmed', 'failed'))
       OR EXISTS (SELECT 1 FROM public.bitcoin_sweep_runs
                   WHERE blockchain_id = target_network AND status NOT IN ('confirmed', 'failed')) THEN
        RAISE EXCEPTION 'a payout or sweep on network % is not finished', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'start_over_refused_payout_in_flight';
    END IF;
    INSERT INTO public.retired_payout_references (external_id, blockchain_id, withdrawal_id)
    SELECT payout.external_id, payout.blockchain_id, payout.id FROM public.withdrawals AS payout
     WHERE payout.blockchain_id = target_network AND payout.external_id IS NOT NULL;
    -- A replay must not hand out an address or a payout that is gone.
    DELETE FROM public.idempotency_keys AS key
     WHERE (key.resource_type = 'deposit_wallet'
            AND key.resource_id IN (SELECT id FROM public.deposit_wallets WHERE blockchain_id = target_network))
        OR (key.resource_type = 'withdrawal'
            AND key.resource_id IN (SELECT id FROM public.withdrawals WHERE blockchain_id = target_network));
    FOR entry IN
        SELECT c.relname, t.tgname
          FROM pg_trigger AS t
          JOIN pg_class AS c ON c.oid = t.tgrelid
          JOIN pg_namespace AS n ON n.oid = c.relnamespace AND n.nspname = 'public'
         WHERE NOT t.tgisinternal AND t.tgenabled = 'O' AND pending ? c.relname
         ORDER BY c.relname, t.tgname
    LOOP
        EXECUTE format('ALTER TABLE public.%I DISABLE TRIGGER %I', entry.relname, entry.tgname);
        switched := switched || ARRAY[entry.relname, entry.tgname];
    END LOOP;
    -- Children before parents, found by the foreign keys themselves: a table still referenced waits for a later round.
    LOOP
        progressed := false;
        FOR entry IN SELECT * FROM jsonb_each_text(pending) ORDER BY key LOOP
            BEGIN
                EXECUTE format('DELETE FROM public.%I WHERE %s', entry.key, entry.value) USING target_network;
                GET DIAGNOSTICS gone = ROW_COUNT;
                pending := pending - entry.key;
                progressed := true;
                IF gone > 0 THEN
                    removed := removed || jsonb_build_object(entry.key, gone);
                END IF;
            EXCEPTION WHEN foreign_key_violation OR restrict_violation THEN
                NULL;
            END;
        END LOOP;
        EXIT WHEN pending = '{}';
        IF NOT progressed THEN
            RAISE EXCEPTION 'rows of network % are still referenced from %', target_network,
                (SELECT string_agg(key, ', ') FROM jsonb_object_keys(pending) AS key)
                USING ERRCODE = '55000', CONSTRAINT = 'start_over_rows_still_referenced';
        END IF;
    END LOOP;
    FOR i IN 1 .. coalesce(array_length(switched, 1), 0) / 2 LOOP
        EXECUTE format('ALTER TABLE public.%I ENABLE TRIGGER %I', switched[2 * i - 1], switched[2 * i]);
    END LOOP;
    UPDATE public.wallet_meta
       SET history_sync_status = 'pending', history_sync_failure_code = NULL, history_sync_failure_message = NULL,
           history_sync_failure_retryable = NULL, history_sync_completed_at = NULL, history_enrollment_attempts = 0,
           history_enrollment_error = NULL, history_enrollment_error_at = NULL
     WHERE blockchain_id = target_network;
    IF forget_custody THEN
        DELETE FROM public.treasury_custody WHERE blockchain_id = target_network;
        GET DIAGNOSTICS gone = ROW_COUNT;
        IF gone > 0 THEN
            removed := removed || jsonb_build_object('treasury_custody', gone);
        END IF;
    END IF;
    RETURN removed;
END;
$function$;

ALTER TABLE public.outbox_events
    DROP CONSTRAINT ck_outbox_events_published,
    ADD COLUMN schema_version integer DEFAULT 1 NOT NULL,
    ADD COLUMN available_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    ADD COLUMN lease_owner character varying(255),
    ADD COLUMN lease_acquired_at timestamp(6) with time zone,
    ADD COLUMN lease_expires_at timestamp(6) with time zone,
    ADD COLUMN attempt_count integer DEFAULT 0 NOT NULL,
    ADD COLUMN last_attempt_at timestamp(6) with time zone,
    ADD COLUMN last_error text,
    ADD COLUMN last_error_at timestamp(6) with time zone,
    ADD CONSTRAINT ck_outbox_events_error CHECK ((((last_error IS NULL) AND (last_error_at IS NULL)) OR ((last_error IS NOT NULL) AND (btrim(last_error) <> ''::text) AND (last_error_at IS NOT NULL)))),
    ADD CONSTRAINT ck_outbox_events_lease CHECK ((((lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)) OR ((lease_owner IS NOT NULL) AND (btrim((lease_owner)::text) <> ''::text) AND (lease_acquired_at IS NOT NULL) AND (lease_expires_at IS NOT NULL) AND (lease_expires_at > lease_acquired_at)))),
    ADD CONSTRAINT ck_outbox_events_published CHECK (((published_at IS NULL) OR ((published_at >= created_at) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)))),
    ADD CONSTRAINT outbox_events_attempt_count_check CHECK ((attempt_count >= 0)),
    ADD CONSTRAINT outbox_events_check CHECK (((last_attempt_at IS NULL) OR (last_attempt_at >= created_at))),
    ADD CONSTRAINT outbox_events_check1 CHECK (((last_error_at IS NULL) OR (last_error_at >= created_at))),
    ADD CONSTRAINT outbox_events_schema_version_check CHECK ((schema_version > 0));
ALTER TABLE public.outbox_events DISABLE TRIGGER USER;
UPDATE public.outbox_events SET available_at = occurred_at;
ALTER TABLE public.outbox_events ENABLE TRIGGER USER;
DROP INDEX public.idx_outbox_events_ready;
CREATE INDEX idx_outbox_events_expired_lease ON public.outbox_events USING btree (lease_expires_at, id) WHERE ((published_at IS NULL) AND (lease_expires_at IS NOT NULL));
CREATE INDEX idx_outbox_events_ready ON public.outbox_events USING btree (available_at, created_at, id) INCLUDE (lease_expires_at, attempt_count) WHERE (published_at IS NULL);

CREATE OR REPLACE FUNCTION public.append_withdrawal_lifecycle_event()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog'
AS $function$
BEGIN
    -- An internal move is no merchant's, so it announces nothing.
    IF NEW.kind <> 'payout' OR (TG_OP = 'UPDATE' AND NEW.status IS NOT DISTINCT FROM OLD.status) OR
       NEW.status = 'signing' THEN
        RETURN NULL;
    END IF;

    -- The key names the status in its older spelling, so a status announced before keeps stopping a repeat.
    INSERT INTO public.outbox_events (
        id, deduplication_key, event_type, aggregate_type,
        aggregate_id, schema_version, payload, occurred_at, available_at,
        created_at
    ) VALUES (
        gen_random_uuid(),
        'withdrawal:' || NEW.id::text || ':withdrawal.' || NEW.status,
        'payout.' || NEW.status,
        'withdrawal',
        NEW.id::text,
        1,
        public.withdrawal_event_payload(NEW),
        NEW.updated_at,
        NEW.updated_at,
        clock_timestamp()
    )
    ON CONFLICT (deduplication_key) DO NOTHING;

    RETURN NULL;
END;
$function$;

CREATE OR REPLACE FUNCTION public.protect_outbox_event_identity()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    IF OLD.published_at IS NOT NULL THEN
        RAISE EXCEPTION 'published outbox events are immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.deduplication_key IS DISTINCT FROM OLD.deduplication_key OR
       NEW.event_type IS DISTINCT FROM OLD.event_type OR
       NEW.aggregate_type IS DISTINCT FROM OLD.aggregate_type OR
       NEW.aggregate_id IS DISTINCT FROM OLD.aggregate_id OR
       NEW.schema_version IS DISTINCT FROM OLD.schema_version OR
       NEW.payload IS DISTINCT FROM OLD.payload OR
       NEW.occurred_at IS DISTINCT FROM OLD.occurred_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbox event identity and payload are immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$function$;

ALTER TABLE public.withdrawals ADD COLUMN raw_amount text;
ALTER TABLE public.withdrawal_reservations ADD COLUMN raw_amount text;
ALTER TABLE public.project_asset_postings ADD COLUMN raw_amount text;
ALTER TABLE public.withdrawals DISABLE TRIGGER USER;
UPDATE public.withdrawals SET raw_amount = amount::text;
ALTER TABLE public.withdrawals ENABLE TRIGGER USER;
ALTER TABLE public.withdrawal_reservations DISABLE TRIGGER USER;
UPDATE public.withdrawal_reservations SET raw_amount = amount::text;
ALTER TABLE public.withdrawal_reservations ENABLE TRIGGER USER;
ALTER TABLE public.project_asset_postings DISABLE TRIGGER USER;
UPDATE public.project_asset_postings SET raw_amount = amount::text;
ALTER TABLE public.project_asset_postings ENABLE TRIGGER USER;
ALTER TABLE public.withdrawals
    ALTER COLUMN raw_amount SET NOT NULL,
    ADD CONSTRAINT withdrawals_check CHECK (((btrim(raw_amount) <> ''::text) AND (raw_amount = (amount)::text)));
ALTER TABLE public.withdrawal_reservations
    ALTER COLUMN raw_amount SET NOT NULL,
    ADD CONSTRAINT withdrawal_reservations_check CHECK (((btrim(raw_amount) <> ''::text) AND (raw_amount = (amount)::text)));
ALTER TABLE public.project_asset_postings
    ALTER COLUMN raw_amount SET NOT NULL,
    ADD CONSTRAINT project_asset_postings_check CHECK (((btrim(raw_amount) <> ''::text) AND (raw_amount = (amount)::text)));
COMMENT ON COLUMN public.withdrawals.raw_amount IS 'Canonical fixed-point string; API responses must serialize this value as JSON text.';

CREATE OR REPLACE FUNCTION public.withdrawal_event_payload(withdrawal withdrawals)
 RETURNS jsonb
 LANGUAGE sql
 STABLE
 SET search_path TO 'pg_catalog'
AS $function$
    SELECT jsonb_strip_nulls(jsonb_build_object(
        'payout_id', withdrawal.id::text,
        'external_id', withdrawal.external_id,
        'network_id', withdrawal.blockchain_id::text,
        'network', (SELECT chain.code FROM public.blockchains AS blockchain
                      JOIN public.chains AS chain ON chain.id = blockchain.chain_id
                     WHERE blockchain.id = withdrawal.blockchain_id),
        'asset_id', withdrawal.chain_asset_id::text,
        'asset', (SELECT coin.code FROM public.chain_assets AS asset
                    JOIN public.coins AS coin ON coin.id = asset.coin_id
                   WHERE asset.id = withdrawal.chain_asset_id),
        'amount', withdrawal.raw_amount,
        'status', withdrawal.status,
        'transaction_id', withdrawal.chain_transaction_id::text,
        'tx_hash', withdrawal.tx_hash,
        'failure', CASE WHEN withdrawal.failure_code IS NOT NULL THEN jsonb_build_object(
            'code', withdrawal.failure_code, 'message', withdrawal.failure_message) END
    ));
$function$;

CREATE OR REPLACE FUNCTION public.protect_withdrawal_reservation()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    posting_account UUID;
    posting_withdrawal UUID;
    posting_blockchain UUID;
    posting_asset UUID;
    posting_amount NUMERIC;
    posting_direction VARCHAR(8);
    posting_role VARCHAR(32);
    posting_source VARCHAR(32);
    reincluded_succeeded BOOLEAN := FALSE;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'withdrawal reservations cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.project_asset_account_id IS DISTINCT FROM OLD.project_asset_account_id OR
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
    IF OLD.status = 'released' AND NEW.status = 'consumed' AND
       OLD.release_reason_code = 'protocol_execution_failed' THEN
        reincluded_succeeded := EXISTS (
            SELECT 1
              FROM public.withdrawals AS withdrawal
             WHERE withdrawal.id = NEW.withdrawal_id
               AND withdrawal.status = 'confirmed');
    END IF;
    IF OLD.status IN ('consumed', 'released') AND NEW IS DISTINCT FROM OLD AND NOT reincluded_succeeded THEN
        RAISE EXCEPTION 'terminal withdrawal reservations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'active' AND NEW.status IN ('consumed', 'released')) OR reincluded_succeeded
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal reservation status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'consumed' THEN
        SELECT project_asset_account_id, withdrawal_id, blockchain_id, chain_asset_id, amount, direction, role, source_type
          INTO posting_account, posting_withdrawal, posting_blockchain, posting_asset, posting_amount, posting_direction, posting_role, posting_source
          FROM project_asset_postings
         WHERE id = NEW.settlement_posting_id;
        IF NOT FOUND OR
           posting_account IS DISTINCT FROM NEW.project_asset_account_id OR
           posting_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
           posting_blockchain IS DISTINCT FROM NEW.blockchain_id OR
           posting_asset IS DISTINCT FROM NEW.chain_asset_id OR
           posting_direction <> 'debit' OR
           (posting_amount > NEW.amount AND NOT (
               -- An OP-stack L1 fee, or a Solana account's rent, can outgrow its hold after signing: the overrun is
               -- named, never refused.
               NEW.purpose IN ('network_fee', 'account_rent') AND EXISTS (
                   SELECT 1
                     FROM public.withdrawals AS withdrawal
                     JOIN public.treasury_incidents AS incident
                       ON incident.chain_transaction_id = withdrawal.chain_transaction_id
                      AND incident.blockchain_id = withdrawal.blockchain_id
                    WHERE withdrawal.id = NEW.withdrawal_id
                      AND incident.chain_asset_id = NEW.chain_asset_id
                      AND incident.kind = CASE NEW.purpose WHEN 'network_fee' THEN 'fee_hold_overrun'
                                                           ELSE 'rent_hold_overrun' END
                      AND incident.amount = NEW.amount - posting_amount))) OR
           posting_source <> 'withdrawal_settlement' OR
           (NEW.purpose = 'principal' AND (
               posting_role <> 'principal' OR
               posting_amount IS DISTINCT FROM NEW.amount
           )) OR
           (NEW.purpose = 'network_fee' AND posting_role <> 'network_fee') THEN
            RAISE EXCEPTION 'reservation consumption must reference its matching settlement debit within the held amount'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    -- Version 53: released for a consumed nonce only once its payout's allocation is proven replaced.
    IF NEW.status = 'released' AND OLD.status = 'active' AND
       NEW.release_reason_code = 'nonce_consumed_elsewhere' AND NOT EXISTS (
        SELECT 1
          FROM public.evm_nonce_allocations AS allocation
         WHERE allocation.withdrawal_id = NEW.withdrawal_id
           AND allocation.blockchain_id = NEW.blockchain_id
           AND allocation.status = 'replaced'
    ) THEN
        RAISE EXCEPTION 'a payout hold is released for a consumed nonce only once its nonce is proven taken'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.protect_withdrawal_identity_and_lifecycle()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    unchanged public.withdrawals;
    outcome_changed BOOLEAN := FALSE;
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.kind IS DISTINCT FROM OLD.kind OR
       NEW.source_wallet_id IS DISTINCT FROM OLD.source_wallet_id OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.max_fee_atomic IS DISTINCT FROM OLD.max_fee_atomic OR
       NEW.after_withdrawal_id IS DISTINCT FROM OLD.after_withdrawal_id OR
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

    IF OLD.status IN ('confirmed', 'failed') AND NEW.status IN ('confirmed', 'failed') AND
       NEW.status <> OLD.status AND
       (NEW.status = 'confirmed' OR NEW.failure_code IN ('protocol_execution_failed', 'failed_by_operator')) THEN
        unchanged := NEW;
        unchanged.status := OLD.status;
        unchanged.failure_code := OLD.failure_code;
        unchanged.failure_message := OLD.failure_message;
        unchanged.failure_retryable := OLD.failure_retryable;
        unchanged.completed_at := OLD.completed_at;
        unchanged.updated_at := OLD.updated_at;
        outcome_changed := unchanged IS NOT DISTINCT FROM OLD AND (EXISTS (
            SELECT 1
              FROM public.outbound_canonical_reorg_cases AS reorg
              JOIN public.chain_transactions AS landed
                ON landed.id = reorg.chain_transaction_id
               AND landed.blockchain_id = reorg.blockchain_id
             WHERE reorg.withdrawal_id = OLD.id
               AND reorg.status IN ('open', 'reappeared')
               AND landed.state = 'confirmed'
               AND NEW.failure_code IS DISTINCT FROM 'failed_by_operator'
               AND public.withdrawal_transaction_outcome(OLD.id, landed.id) = (NEW.status = 'confirmed')) OR (
            -- A confirmed Tron payout a reorg took that can land no more, failed by the reorg case's door.
            NEW.failure_code = 'failed_by_operator' AND
            public.tron_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) AND EXISTS (
                SELECT 1
                  FROM public.outbound_canonical_reorg_cases AS reorg
                  JOIN public.chain_transactions AS reverted
                    ON reverted.id = reorg.chain_transaction_id
                   AND reverted.blockchain_id = reorg.blockchain_id
                 WHERE reorg.withdrawal_id = OLD.id
                   AND reorg.status = 'open'
                   AND reorg.former_withdrawal_status = 'confirmed'
                   AND reverted.state = 'reverted')));
    END IF;

    IF OLD.status IN ('confirmed', 'failed') AND NEW IS DISTINCT FROM OLD AND
       NOT outcome_changed THEN
        RAISE EXCEPTION 'terminal withdrawal is immutable'
            USING ERRCODE = '55000';
    END IF;

    -- Only its reconciliation case, or proof another transaction took the nonce, ends an EVM payout's live nonce.
    IF OLD.status = 'signing' AND NEW.status IN ('queued', 'failed') AND
       public.evm_payout_holds_a_live_nonce(OLD.id) THEN
        RAISE EXCEPTION 'an EVM payout holding a live nonce cannot leave signing unsent: its reconciliation case ends it'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('signing', 'failed')) OR
        (OLD.status = 'signing' AND NEW.status IN ('queued', 'broadcast', 'failed')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirming', 'confirmed', 'failed')) OR
        (OLD.status = 'confirming' AND NEW.status IN ('confirmed', 'failed')) OR
        -- A reorg took the transaction an unsettled payout was linked to at inclusion: unlinked, it waits as broadcast
        -- for that transaction, or another it signed, to land.
        (OLD.status = 'confirming' AND NEW.status = 'broadcast' AND NEW.chain_transaction_id IS NULL AND EXISTS (
             SELECT 1
               FROM public.chain_transactions AS reverted
              WHERE reverted.id = OLD.chain_transaction_id
                AND reverted.blockchain_id = OLD.blockchain_id
                AND reverted.state = 'reverted')) OR
        -- Version 31: every account-model family proves its own absence. The
        -- three read different sidecars and are exclusive by construction, each
        -- requiring an intent of its own family.
        (OLD.status = 'broadcast' AND NEW.status = 'queued' AND (
         public.xrpl_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) OR
         public.solana_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) OR
         public.tron_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id))) OR
        -- A queued XRPL withdrawal may follow its own transaction onto the
        -- chain, and only the exact hash it signed.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.signed_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.tx_hash
                -- Migration 68's guard, reproduced. A reverted row is not a
                -- landing; dropping this here would silently widen the XRPL
                -- lane while adding the Bitcoin one.
                AND landed.state <> 'reverted'
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.protocol = 'xrpl'
                AND signed.tx_hash = NEW.tx_hash)) OR
        -- And so may a queued Bitcoin withdrawal, over any of its own intents:
        -- they all spend one reservation, so they name one payment.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.bitcoin_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.txid
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.txid = NEW.tx_hash
                AND landed.state <> 'reverted')) OR
        -- And over the confirmed transaction that spent its coins and paid its destination, which the spent-coins door
        -- confirms it on. With none the comparison is NULL, which would leave this whole test NULL and admit anything.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND
         COALESCE(NEW.tx_hash = public.bitcoin_payout_paid_by(OLD.id, OLD.blockchain_id), FALSE)) OR
        outcome_changed
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.validate_withdrawal_asset_and_amount()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    configured_model VARCHAR(32);
    configured_decimals INTEGER;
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
           state.state,
           -- A sweep moves an asset its enabled policy sweeps; a payout or a gas top-up one the treasury pays out.
           CASE WHEN NEW.kind = 'sweep' THEN EXISTS (
                    SELECT 1 FROM chain_sweep_policies AS policy
                     WHERE policy.chain_asset_id = asset.id AND policy.blockchain_id = asset.blockchain_id
                       AND policy.enabled)
                ELSE state.withdraw_enabled END
      INTO configured_model,
           configured_decimals,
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
$function$;

DROP FUNCTION public.validate_outbound_exact_asset_amount(uuid, uuid, numeric);
CREATE OR REPLACE FUNCTION public.validate_outbound_exact_asset_amount(checked_chain_asset_id uuid, checked_blockchain_id uuid, checked_amount numeric, checked_raw_amount text)
 RETURNS void
 LANGUAGE plpgsql
AS $function$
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
$function$;

GRANT EXECUTE ON FUNCTION public.validate_outbound_exact_asset_amount(uuid, uuid, numeric, text) TO fiatless_runtime;

CREATE OR REPLACE FUNCTION public.validate_new_withdrawal_reservation()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    account_status VARCHAR(16);
    withdrawal_status VARCHAR(16);
    withdrawal_kind VARCHAR(16);
    withdrawal_asset UUID;
    withdrawal_amount NUMERIC;
    current_fence BIGINT;
    current_owner VARCHAR(255);
    current_lease_expires_at TIMESTAMPTZ;
    asset_standard VARCHAR(32);
    posted_balance NUMERIC;
    reserved_balance NUMERIC;
BEGIN
    IF NEW.status <> 'active' THEN
        RAISE EXCEPTION 'new withdrawal reservation must be active'
            USING ERRCODE = '23514';
    END IF;

    SELECT status, kind, chain_asset_id, amount, lease_fencing_token, lease_owner,
           lease_expires_at
      INTO withdrawal_status, withdrawal_kind, withdrawal_asset, withdrawal_amount, current_fence,
           current_owner, current_lease_expires_at
      FROM public.withdrawals
     WHERE id = NEW.withdrawal_id
       AND blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR withdrawal_status <> 'signing' OR
       current_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
       current_owner IS DISTINCT FROM NEW.reserved_by OR
       current_lease_expires_at IS NULL OR
       current_lease_expires_at <= clock_timestamp() THEN
        RAISE EXCEPTION 'withdrawal reservation was attempted by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;

    SELECT account.status
      INTO account_status
      FROM public.project_asset_accounts AS account
     WHERE account.id = NEW.project_asset_account_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR account_status <> 'active' THEN
        RAISE EXCEPTION 'withdrawal reservation requires an active matching project asset account'
            USING ERRCODE = '23514';
    END IF;

    PERFORM public.validate_outbound_exact_asset_amount(
        NEW.chain_asset_id, NEW.blockchain_id, NEW.amount, NEW.raw_amount
    );

    IF NEW.purpose = 'principal' THEN
        -- A sweep's amount leaves a deposit address, not a ledger account: it holds only its fee.
        IF withdrawal_kind = 'sweep' THEN
            RAISE EXCEPTION 'a sweep holds no principal'
                USING ERRCODE = '23514', CONSTRAINT = 'sweep_holds_no_principal';
        END IF;
        IF NEW.chain_asset_id IS DISTINCT FROM withdrawal_asset OR
           NEW.amount IS DISTINCT FROM withdrawal_amount THEN
            RAISE EXCEPTION 'principal reservation must exactly match withdrawal asset and amount'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        SELECT standard
          INTO asset_standard
          FROM public.chain_assets
         WHERE id = NEW.chain_asset_id
           AND blockchain_id = NEW.blockchain_id;
        IF asset_standard IS DISTINCT FROM 'native' THEN
            RAISE EXCEPTION 'network-fee reservation must use the network native asset'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT COALESCE((SELECT balance.posted FROM public.project_asset_account_balances AS balance
                      WHERE balance.project_asset_account_id = NEW.project_asset_account_id), 0)
      INTO posted_balance;
    SELECT COALESCE(SUM(hold.amount), 0)
      INTO reserved_balance
      FROM public.active_project_asset_holds AS hold
     WHERE hold.project_asset_account_id = NEW.project_asset_account_id;
    IF posted_balance - reserved_balance < NEW.amount THEN
        RAISE EXCEPTION 'insufficient confirmed project asset balance for reservation'
            USING ERRCODE = '23514', CONSTRAINT = 'reservation_within_posted_balance';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.lock_project_asset_posting_account()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    PERFORM 1
      FROM project_asset_accounts
     WHERE id = NEW.project_asset_account_id
       AND blockchain_id = NEW.blockchain_id
       AND chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'posting account identity does not match network/asset'
            USING ERRCODE = '23503';
    END IF;
    PERFORM validate_outbound_exact_asset_amount(
        NEW.chain_asset_id, NEW.blockchain_id, NEW.amount, NEW.raw_amount
    );
    RETURN NEW;
END;
$function$;

DROP VIEW public.active_project_asset_holds;
CREATE VIEW public.active_project_asset_holds AS
 SELECT reservation.project_asset_account_id,
    reservation.blockchain_id,
    reservation.chain_asset_id,
    reservation.amount,
    reservation.raw_amount,
    'withdrawal'::text AS hold_kind,
    reservation.id AS hold_id,
    reservation.withdrawal_id AS owner_id,
    reservation.created_at
   FROM withdrawal_reservations reservation
  WHERE reservation.status::text = 'active'::text;

GRANT SELECT ON TABLE public.active_project_asset_holds TO fiatless_runtime;

COMMIT;
