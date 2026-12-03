BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;


-- An ingest conflict is evidence the halt and the failed history job point to, kept as an append-only log: nothing
-- ever resolved or rejected one, so its alert could never clear. One row an event, as before.
DO $conflicts$
BEGIN
    IF EXISTS (SELECT 1 FROM public.chain_ingest_conflicts WHERE status <> 'open') THEN
        RAISE EXCEPTION 'a chain_ingest_conflicts row is resolved or rejected; nothing writes either'
            USING ERRCODE = '55000', CONSTRAINT = 'trim_refused_settled_ingest_conflict';
    END IF;
END;
$conflicts$;
DROP TRIGGER chain_ingest_conflicts_identity_immutable ON public.chain_ingest_conflicts;
DROP FUNCTION public.protect_chain_ingest_conflict_identity();
DROP INDEX public.idx_chain_ingest_conflicts_status;
DROP INDEX public.uq_chain_ingest_conflicts_open_event;
ALTER TABLE public.chain_ingest_conflicts
    DROP CONSTRAINT ck_chain_ingest_conflicts_resolution,
    DROP CONSTRAINT chain_ingest_conflicts_check,
    DROP CONSTRAINT chain_ingest_conflicts_status_check,
    DROP COLUMN status,
    DROP COLUMN resolved_at,
    DROP COLUMN resolved_by,
    DROP COLUMN resolution;
CREATE UNIQUE INDEX uq_chain_ingest_conflicts_event ON public.chain_ingest_conflicts USING btree (blockchain_id, event_key);
REVOKE UPDATE, DELETE ON TABLE public.chain_ingest_conflicts FROM fiatless_runtime;

-- A history job that waits to retry is a pending one carrying its last error, and one that spent its budget failed,
-- its wallet naming history_backfill_attempts_exhausted: 'retry' and 'dead' only renamed those. The capture, attempt
-- and update times had no reader.
CREATE OR REPLACE FUNCTION public.protect_history_backfill_job_identity()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    IF OLD.status IN ('completed', 'failed', 'cancelled') THEN
        RAISE EXCEPTION 'terminal history backfill jobs are immutable; create a new generation'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.wallet_id IS DISTINCT FROM OLD.wallet_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.provider IS DISTINCT FROM OLD.provider OR
       NEW.stream IS DISTINCT FROM OLD.stream OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'history backfill job identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.frozen_upper_boundary IS NOT NULL AND
       NEW.frozen_upper_boundary IS DISTINCT FROM OLD.frozen_upper_boundary THEN
        RAISE EXCEPTION 'history backfill upper boundary is frozen once captured'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$function$;

-- 'dead' is no longer terminal above, so its rows fold into 'failed' through the guard.
UPDATE public.history_backfill_jobs SET status = 'pending' WHERE status = 'retry';
UPDATE public.history_backfill_jobs SET status = 'failed' WHERE status = 'dead';

DROP INDEX public.idx_history_backfill_jobs_ready;
ALTER TABLE public.history_backfill_jobs
    DROP CONSTRAINT history_backfill_jobs_status_check,
    DROP CONSTRAINT ck_history_backfill_jobs_retry,
    DROP CONSTRAINT ck_history_backfill_jobs_terminal,
    DROP CONSTRAINT ck_history_backfill_jobs_boundary,
    DROP CONSTRAINT history_backfill_jobs_check,
    DROP CONSTRAINT history_backfill_jobs_check1,
    DROP CONSTRAINT history_backfill_jobs_check4,
    DROP COLUMN boundary_captured_at,
    DROP COLUMN last_attempt_at,
    DROP COLUMN updated_at,
    ADD CONSTRAINT history_backfill_jobs_status_check CHECK (((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('running'::character varying)::text, ('completed'::character varying)::text, ('failed'::character varying)::text, ('cancelled'::character varying)::text]))),
    ADD CONSTRAINT ck_history_backfill_jobs_retry CHECK (((((status)::text = 'pending'::text) AND (next_attempt_at IS NOT NULL)) OR ((status)::text <> 'pending'::text))),
    ADD CONSTRAINT ck_history_backfill_jobs_terminal CHECK (((((status)::text = ANY (ARRAY[('completed'::character varying)::text, ('failed'::character varying)::text, ('cancelled'::character varying)::text])) AND (completed_at IS NOT NULL)) OR (((status)::text <> ALL (ARRAY[('completed'::character varying)::text, ('failed'::character varying)::text, ('cancelled'::character varying)::text])) AND (completed_at IS NULL)))),
    ADD CONSTRAINT ck_history_backfill_jobs_boundary CHECK (((frozen_upper_boundary IS NULL) OR (jsonb_typeof(frozen_upper_boundary) = 'object'::text)));
CREATE INDEX idx_history_backfill_jobs_ready ON public.history_backfill_jobs USING btree (blockchain_id, provider, stream, next_attempt_at, created_at, id) WHERE ((status)::text = 'pending'::text);
ALTER TABLE public.history_backfill_job_assets DROP COLUMN created_at;

-- POST /wallets writes a customer address active, with its address, in one transaction: the allocation worker's
-- statuses, queue, lease, retry and failure columns, the routing tag nothing ever set and the requested address type
-- that always equalled the actual one went with it. A history failure is never retryable, so that flag goes too.
DO $wallets$
BEGIN
    IF EXISTS (SELECT 1 FROM public.deposit_wallets
                WHERE status <> 'active' OR wallet_id IS NULL OR address IS NULL OR actual_address_type IS NULL
                   OR routing_tag IS NOT NULL OR requested_address_type <> actual_address_type) THEN
        RAISE EXCEPTION 'a deposit wallet is not active with its address, or holds a routing tag or another type than it asked for'
            USING ERRCODE = '55000', CONSTRAINT = 'trim_refused_unallocated_deposit_wallet';
    END IF;
END;
$wallets$;
DROP TRIGGER deposit_wallets_recovery_hold ON public.deposit_wallets;
CREATE OR REPLACE FUNCTION public.hold_new_work_during_recovery()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    claimed boolean;
    exhausted boolean := FALSE;
BEGIN
    IF TG_TABLE_NAME = 'withdrawals' THEN
        claimed := OLD.status = 'queued' AND NEW.status = 'signing';
        exhausted := NEW.status = 'failed' AND OLD.status <> 'failed' AND
                     COALESCE(NEW.failure_code, '') = 'attempts_exhausted';
    ELSE
        claimed := NEW.lease_fencing_token > OLD.lease_fencing_token;
    END IF;
    -- Nested, not ANDed: every other update of these rows reads nothing.
    IF NOT claimed AND NOT exhausted THEN
        RETURN NEW;
    END IF;
    IF NOT public.recovery_hold_open() THEN
        RETURN NEW;
    END IF;
    IF exhausted THEN
        RAISE EXCEPTION 'withdrawal % keeps its last attempt while a point-in-time recovery is open: recovery-match-payout settles it on a transfer that paid it, and its lane fails it once the recovery is accepted; run fiatless recovery-status',
            NEW.id
            USING ERRCODE = '55000';
    END IF;
    -- recovery-match-payout's own claim settles a payout the chain shows paid; it signs nothing.
    IF TG_TABLE_NAME = 'withdrawals' AND EXISTS (
        SELECT 1
          FROM public.recovery_outflow_decisions AS decision
          JOIN public.recovery_holds AS hold ON hold.id = decision.hold_id AND hold.accepted_at IS NULL
         WHERE decision.withdrawal_id = NEW.id) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% % waits while a point-in-time recovery is open: run fiatless recovery-status',
        TG_TABLE_NAME, NEW.id
        USING ERRCODE = '55000';
END;
$function$;
DROP TRIGGER deposit_wallets_console_notify_update ON public.deposit_wallets;
CREATE TRIGGER deposit_wallets_console_notify_update AFTER UPDATE OF status, address, actual_address_type, history_sync_status, history_sync_failure_code, history_sync_failure_message, history_sync_completed_at ON public.deposit_wallets FOR EACH ROW WHEN (((((((((old.status)::text IS DISTINCT FROM (new.status)::text) OR (old.address IS DISTINCT FROM new.address)) OR ((old.actual_address_type)::text IS DISTINCT FROM (new.actual_address_type)::text)) OR ((old.history_sync_status)::text IS DISTINCT FROM (new.history_sync_status)::text)) OR ((old.history_sync_failure_code)::text IS DISTINCT FROM (new.history_sync_failure_code)::text)) OR (old.history_sync_failure_message IS DISTINCT FROM new.history_sync_failure_message)) OR (old.history_sync_completed_at IS DISTINCT FROM new.history_sync_completed_at))) EXECUTE FUNCTION public.notify_console_change();
CREATE OR REPLACE FUNCTION public.protect_deposit_wallet_identity()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.external_id IS DISTINCT FROM OLD.external_id OR
       NEW.accepts_all_assets IS DISTINCT FROM OLD.accepts_all_assets OR
       NEW.requested_by IS DISTINCT FROM OLD.requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'deposit wallet command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.wallet_id IS DISTINCT FROM OLD.wallet_id OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.actual_address_type IS DISTINCT FROM OLD.actual_address_type THEN
        RAISE EXCEPTION 'allocated deposit wallet identity is immutable'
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
     WHERE key.resource_id IN (SELECT id FROM public.deposit_wallets WHERE blockchain_id = target_network)
        OR key.resource_id IN (SELECT id FROM public.withdrawals WHERE blockchain_id = target_network);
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
           history_sync_completed_at = NULL, history_enrollment_attempts = 0,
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
CREATE OR REPLACE FUNCTION public.rebind_chain_signer_binding(target_network uuid, new_profile text, new_scheme text, new_coin_type bigint, new_address text, new_path text, rebound_by text, rebind_reason text, audit_id uuid)
 RETURNS integer
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    bound public.chain_signer_bindings%ROWTYPE;
    root uuid;
    next_revision integer;
    held jsonb;
BEGIN
    SELECT * INTO bound FROM public.chain_signer_bindings WHERE blockchain_id = target_network FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'network % has no treasury binding to replace', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_needs_a_binding';
    END IF;
    IF bound.signer_profile = new_profile AND bound.derivation_scheme = new_scheme AND bound.coin_type = new_coin_type
       AND bound.main_address = new_address AND bound.main_derivation_path = new_path THEN
        RAISE EXCEPTION 'the treasury is already bound to this identity'
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_changes_nothing';
    END IF;
    SELECT meta.id INTO root FROM public.wallet_meta AS meta WHERE meta.blockchain_id = target_network FOR UPDATE;
    -- The old seed's customer addresses would keep crediting money this seed can never sweep.
    IF EXISTS (SELECT 1 FROM public.deposit_wallets WHERE blockchain_id = target_network)
       OR EXISTS (SELECT 1 FROM public.wallets AS issued WHERE issued.meta_id = root AND issued."index" <> 0) THEN
        RAISE EXCEPTION 'network % issued customer addresses from the bound seed', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_refused_customer_addresses';
    END IF;
    -- A ledger that counts anything here counts it at the old treasury.
    IF EXISTS (SELECT 1 FROM public.project_asset_postings WHERE blockchain_id = target_network) THEN
        RAISE EXCEPTION 'the ledger counts money on network %', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_refused_ledger_counts_money';
    END IF;
    IF EXISTS (SELECT 1 FROM public.withdrawals
                WHERE blockchain_id = target_network AND status NOT IN ('confirmed', 'failed', 'cancelled')) THEN
        RAISE EXCEPTION 'a payout on network % is not finished', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_refused_payout_in_flight';
    END IF;
    -- A walk of the old treasury would mark the new one's history complete.
    IF EXISTS (SELECT 1 FROM public.history_backfill_jobs AS job
                 JOIN public.wallets AS main ON main.id = job.wallet_id
                WHERE main.meta_id = root AND main."index" = 0
                  AND job.status NOT IN ('completed', 'failed', 'cancelled')) THEN
        RAISE EXCEPTION 'the old treasury''s history walk on network % is still running', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_refused_history_running';
    END IF;

    SELECT COALESCE(jsonb_agg(jsonb_build_object(
               'chain_asset_id', custody.chain_asset_id, 'amount', trim_scale(custody.treasury_balance)::text,
               'position', custody.position, 'read_at', custody.read_at) ORDER BY custody.chain_asset_id), '[]'::jsonb)
      INTO held
      FROM public.treasury_custody AS custody
     WHERE custody.blockchain_id = target_network AND custody.treasury_balance > 0;
    next_revision := COALESCE((SELECT max(revision) FROM public.chain_signer_binding_revisions
                                WHERE blockchain_id = target_network), 0) + 1;
    INSERT INTO public.chain_signer_binding_revisions (
        blockchain_id, revision,
        previous_signer_profile, previous_derivation_scheme, previous_coin_type, previous_main_address,
        previous_main_derivation_path,
        signer_profile, derivation_scheme, coin_type, main_address, main_derivation_path,
        left_behind, audit_event_id, created_by, change_reason
    ) VALUES (
        target_network, next_revision,
        bound.signer_profile, bound.derivation_scheme, bound.coin_type, bound.main_address, bound.main_derivation_path,
        new_profile, new_scheme, new_coin_type, new_address, new_path,
        held, audit_id, rebound_by, rebind_reason
    );
    UPDATE public.chain_signer_bindings
       SET signer_profile = new_profile, derivation_scheme = new_scheme, coin_type = new_coin_type,
           main_address = new_address, main_derivation_path = new_path, activated_at = clock_timestamp(),
           created_by = rebound_by, change_reason = rebind_reason
     WHERE blockchain_id = target_network;
    IF root IS NOT NULL THEN
        UPDATE public.wallet_meta
           SET main_wallet = new_address, history_sync_status = 'pending', history_sync_failure_code = NULL,
               history_sync_failure_message = NULL,
               history_sync_completed_at = NULL, history_enrollment_attempts = 0, history_enrollment_error = NULL,
               history_enrollment_error_at = NULL
         WHERE id = root;
        UPDATE public.wallets AS main SET address = new_address, derivation_path = new_path
         WHERE main.meta_id = root AND main."index" = 0;
    END IF;
    DELETE FROM public.treasury_custody WHERE blockchain_id = target_network;
    RETURN next_revision;
END;
$function$;
DROP INDEX public.idx_deposit_wallets_expired_lease;
DROP INDEX public.idx_deposit_wallets_ready;
DROP INDEX public.idx_deposit_wallets_activated;
ALTER TABLE public.deposit_wallets
    DROP CONSTRAINT ck_deposit_wallets_allocation,
    DROP CONSTRAINT ck_deposit_wallets_attempts,
    DROP CONSTRAINT ck_deposit_wallets_error,
    DROP CONSTRAINT ck_deposit_wallets_history_result,
    DROP CONSTRAINT ck_deposit_wallets_lease,
    DROP CONSTRAINT ck_deposit_wallets_public_failure,
    DROP CONSTRAINT ck_deposit_wallets_queue,
    DROP CONSTRAINT ck_deposit_wallets_terminal,
    DROP CONSTRAINT deposit_wallets_attempt_count_check,
    DROP CONSTRAINT deposit_wallets_check,
    DROP CONSTRAINT deposit_wallets_check1,
    DROP CONSTRAINT deposit_wallets_check3,
    DROP CONSTRAINT deposit_wallets_max_attempts_check,
    DROP CONSTRAINT deposit_wallets_requested_address_type_check,
    DROP CONSTRAINT deposit_wallets_routing_tag_check,
    DROP CONSTRAINT deposit_wallets_status_check,
    DROP COLUMN requested_address_type,
    DROP COLUMN routing_tag,
    DROP COLUMN history_sync_failure_retryable,
    DROP COLUMN attempt_count,
    DROP COLUMN max_attempts,
    DROP COLUMN next_attempt_at,
    DROP COLUMN last_attempt_at,
    DROP COLUMN lease_owner,
    DROP COLUMN lease_acquired_at,
    DROP COLUMN lease_expires_at,
    DROP COLUMN last_error,
    DROP COLUMN last_error_at,
    DROP COLUMN failure_code,
    DROP COLUMN failure_message,
    DROP COLUMN failure_retryable,
    DROP COLUMN completed_at,
    ALTER COLUMN status SET DEFAULT 'active'::character varying,
    ALTER COLUMN wallet_id SET NOT NULL,
    ALTER COLUMN address SET NOT NULL,
    ALTER COLUMN actual_address_type SET NOT NULL,
    ADD CONSTRAINT deposit_wallets_status_check CHECK (((status)::text = 'active'::text)),
    ADD CONSTRAINT ck_deposit_wallets_allocation CHECK (((btrim(address) <> ''::text) AND (btrim((actual_address_type)::text) <> ''::text))),
    ADD CONSTRAINT ck_deposit_wallets_history_result CHECK (((((history_sync_status)::text = 'failed'::text) AND (history_sync_failure_code IS NOT NULL) AND (btrim((history_sync_failure_code)::text) <> ''::text) AND (history_sync_failure_message IS NOT NULL) AND (btrim(history_sync_failure_message) <> ''::text) AND (history_sync_completed_at IS NULL)) OR (((history_sync_status)::text = 'completed'::text) AND (history_sync_failure_code IS NULL) AND (history_sync_failure_message IS NULL) AND (history_sync_completed_at IS NOT NULL)) OR (((history_sync_status)::text = ANY (ARRAY[('pending'::character varying)::text, ('running'::character varying)::text])) AND (history_sync_failure_code IS NULL) AND (history_sync_failure_message IS NULL) AND (history_sync_completed_at IS NULL))));
ALTER TABLE public.wallet_meta
    DROP CONSTRAINT ck_wallet_meta_history_result,
    DROP COLUMN history_sync_failure_retryable,
    ADD CONSTRAINT ck_wallet_meta_history_result CHECK (((((history_sync_status)::text = 'failed'::text) AND (history_sync_failure_code IS NOT NULL) AND (btrim((history_sync_failure_code)::text) <> ''::text) AND (history_sync_failure_message IS NOT NULL) AND (btrim(history_sync_failure_message) <> ''::text) AND (history_sync_completed_at IS NULL)) OR (((history_sync_status)::text = 'completed'::text) AND (history_sync_failure_code IS NULL) AND (history_sync_failure_message IS NULL) AND (history_sync_completed_at IS NOT NULL)) OR (((history_sync_status)::text = ANY ((ARRAY['pending'::character varying, 'running'::character varying])::text[])) AND (history_sync_failure_code IS NULL) AND (history_sync_failure_message IS NULL) AND (history_sync_completed_at IS NULL))));

-- A payout has no memo: nothing accepts one, and the EVM claim refused any that did. Its failure is never retryable,
-- every writer said so, and nothing read the flag.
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
       NEW.destination_type IS DISTINCT FROM OLD.destination_type OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.destination_tag IS DISTINCT FROM OLD.destination_tag OR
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
        -- An operator's approval queues a payout that waited for one; a rejection fails it.
        (OLD.status = 'needs_approval' AND NEW.status IN ('queued', 'failed')) OR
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
ALTER TABLE public.withdrawals
    DROP CONSTRAINT withdrawals_destination_memo_check,
    DROP COLUMN destination_memo,
    DROP CONSTRAINT ck_withdrawals_public_failure,
    DROP COLUMN failure_retryable,
    ADD CONSTRAINT ck_withdrawals_public_failure CHECK (((((status)::text = 'failed'::text) AND (failure_code IS NOT NULL) AND (btrim((failure_code)::text) <> ''::text) AND (failure_message IS NOT NULL) AND (btrim(failure_message) <> ''::text)) OR (((status)::text <> 'failed'::text) AND (failure_code IS NULL) AND (failure_message IS NULL))));

-- Count is the only confirmation rule: no policy names a mode or a phase, so a transaction's snapshot is its count and
-- the counts are always set.
DO $confirmations$
BEGIN
    IF EXISTS (SELECT 1 FROM public.confirmation_policies
                WHERE mode <> 'count' OR target_phase IS NOT NULL OR required_confirmation_count IS NULL)
       OR EXISTS (SELECT 1 FROM public.chain_transactions
                   WHERE confirmation_mode <> 'count' OR target_phase IS NOT NULL OR current_phase IS NOT NULL
                      OR required_confirmation_count IS NULL OR current_confirmation_count IS NULL) THEN
        RAISE EXCEPTION 'a confirmation policy or transaction confirms by another rule than a count'
            USING ERRCODE = '55000', CONSTRAINT = 'trim_refused_confirmation_mode';
    END IF;
END;
$confirmations$;
CREATE OR REPLACE FUNCTION public.validate_chain_transaction_snapshot()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    policy_required BIGINT;
    block_position BIGINT;
    block_status VARCHAR(16);
    canonical_block_hash TEXT;
BEGIN
    IF TG_OP = 'UPDATE' AND (
        NEW.id IS DISTINCT FROM OLD.id OR
        NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
        NEW.tx_hash IS DISTINCT FROM OLD.tx_hash OR
        NEW.effective_policy_id IS DISTINCT FROM OLD.effective_policy_id OR
        NEW.effective_policy_version IS DISTINCT FROM OLD.effective_policy_version OR
        NEW.required_confirmation_count IS DISTINCT FROM OLD.required_confirmation_count OR
        NEW.created_at IS DISTINCT FROM OLD.created_at
    ) THEN
        RAISE EXCEPTION 'chain transaction identity and confirmation policy snapshot are immutable'
            USING ERRCODE = '55000';
    END IF;

    SELECT required_confirmation_count
      INTO policy_required
      FROM confirmation_policies
     WHERE id = NEW.effective_policy_id
       AND version = NEW.effective_policy_version
       AND blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'confirmation policy version does not belong to transaction blockchain'
            USING ERRCODE = '23503';
    END IF;

    IF NEW.required_confirmation_count IS DISTINCT FROM policy_required THEN
        RAISE EXCEPTION 'chain transaction confirmation snapshot differs from effective policy version'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.inclusion_block_id IS NOT NULL THEN
        SELECT position, status, block_hash
          INTO block_position, block_status, canonical_block_hash
          FROM chain_blocks
         WHERE id = NEW.inclusion_block_id
           AND blockchain_id = NEW.blockchain_id;

        IF NOT FOUND THEN
            RAISE EXCEPTION 'inclusion block does not belong to transaction blockchain'
                USING ERRCODE = '23503';
        END IF;
        IF block_position IS DISTINCT FROM NEW.inclusion_position OR
           canonical_block_hash IS DISTINCT FROM NEW.inclusion_block_hash THEN
            RAISE EXCEPTION 'inclusion block position/hash differs from transaction inclusion'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.state IN ('confirming', 'confirmed') AND block_status <> 'canonical' THEN
            RAISE EXCEPTION 'confirming or confirmed transaction must reference a canonical inclusion block'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    RETURN NEW;
END;
$function$;
CREATE OR REPLACE FUNCTION public.evm_confirmed_position(checked_blockchain_id uuid)
 RETURNS bigint
 LANGUAGE sql
 STABLE
 SET search_path TO 'pg_catalog', 'public'
AS $function$
    SELECT checkpoint.next_position - policy.required_confirmation_count
      FROM public.chain_sync_checkpoints AS checkpoint
      JOIN public.confirmation_policy_heads AS head
        ON head.blockchain_id = checkpoint.blockchain_id
      JOIN public.confirmation_policies AS policy
        ON policy.id = head.policy_id
       AND policy.version = head.policy_version
       AND policy.blockchain_id = head.blockchain_id
     WHERE checkpoint.blockchain_id = checked_blockchain_id
       AND checkpoint.stream = 'live:evm:canonical:v1'
       AND checkpoint.halted_at IS NULL
       AND checkpoint.scanner_stale IS FALSE
       AND checkpoint.last_error IS NULL;
$function$;
DROP VIEW public.customer_payments;
DROP VIEW public.wallet_transactions;
DROP TRIGGER chain_transactions_console_notify_update ON public.chain_transactions;
CREATE TRIGGER chain_transactions_console_notify_update AFTER UPDATE OF state, current_confirmation_count, remaining_confirmation_count, progress_percent, scanner_stale, sender_address, recipient_address, fee, confirmed_at ON public.chain_transactions FOR EACH ROW WHEN ((((((((((((old.state)::text IS DISTINCT FROM (new.state)::text) OR (old.current_confirmation_count IS DISTINCT FROM new.current_confirmation_count)) OR (old.remaining_confirmation_count IS DISTINCT FROM new.remaining_confirmation_count)) OR (old.progress_percent IS DISTINCT FROM new.progress_percent))) OR (old.scanner_stale IS DISTINCT FROM new.scanner_stale)) OR (old.sender_address IS DISTINCT FROM new.sender_address)) OR (old.recipient_address IS DISTINCT FROM new.recipient_address)) OR (old.fee IS DISTINCT FROM new.fee)) OR (old.confirmed_at IS DISTINCT FROM new.confirmed_at))) EXECUTE FUNCTION public.notify_console_change();
ALTER TABLE public.chain_transactions
    DROP CONSTRAINT chain_transactions_confirmation_mode_check,
    DROP CONSTRAINT ck_chain_transactions_calculation_shape,
    DROP CONSTRAINT ck_chain_transactions_confirmation_state,
    DROP CONSTRAINT ck_chain_transactions_snapshot,
    DROP COLUMN confirmation_mode,
    DROP COLUMN target_phase,
    DROP COLUMN current_phase,
    ALTER COLUMN required_confirmation_count SET NOT NULL,
    ALTER COLUMN current_confirmation_count SET NOT NULL,
    ADD CONSTRAINT ck_chain_transactions_calculation_shape CHECK (((current_confirmation_count >= 0) AND (remaining_confirmation_count IS NOT NULL) AND (remaining_confirmation_count >= 0) AND (progress_percent IS NOT NULL) AND ((progress_percent >= 0) AND (progress_percent <= 100)) AND (((current_confirmation_count < required_confirmation_count) AND (remaining_confirmation_count = (required_confirmation_count - current_confirmation_count))) OR ((current_confirmation_count >= required_confirmation_count) AND (remaining_confirmation_count = 0))) AND ((progress_percent)::numeric = LEAST((100)::numeric, floor((((current_confirmation_count)::numeric * (100)::numeric) / (NULLIF(required_confirmation_count, 0))::numeric)))) AND ((((state)::text = 'reverted'::text) AND (required_position IS NULL)) OR (((state)::text <> 'reverted'::text) AND (((inclusion_position IS NULL) AND (required_position IS NULL)) OR ((inclusion_position IS NOT NULL) AND (required_position = ((inclusion_position + required_confirmation_count) - 1)))))))),
    ADD CONSTRAINT ck_chain_transactions_confirmation_state CHECK (((((state)::text = ANY (ARRAY[('detected'::character varying)::text, ('reverted'::character varying)::text])) AND (current_confirmation_count = 0)) OR (((state)::text = 'confirming'::text) AND (current_confirmation_count > 0) AND (current_confirmation_count < required_confirmation_count)) OR (((state)::text = 'confirmed'::text) AND (current_confirmation_count >= required_confirmation_count)))),
    ADD CONSTRAINT ck_chain_transactions_snapshot CHECK ((required_confirmation_count > 0));
ALTER TABLE public.confirmation_policies
    DROP CONSTRAINT confirmation_policies_mode_check,
    DROP CONSTRAINT ck_confirmation_policies_configuration,
    DROP COLUMN mode,
    DROP COLUMN target_phase,
    ALTER COLUMN required_confirmation_count SET NOT NULL,
    ADD CONSTRAINT ck_confirmation_policies_configuration CHECK ((required_confirmation_count > 0));
CREATE VIEW public.wallet_transactions AS
SELECT
    movement.wallet_id::text || ':' || movement.chain_asset_id::text || ':' || movement.chain_transaction_id::text AS id,
    movement.wallet_id,
    movement.chain_asset_id,
    movement.chain_transaction_id,
    movement.blockchain_id,
    chain_tx.tx_hash,
    chain_tx.state,
    chain_tx.current_confirmation_count,
    chain_tx.required_confirmation_count,
    chain_tx.remaining_confirmation_count,
    chain_tx.progress_percent,
    chain_tx.scanner_stale,
    chain_tx.sender_address,
    chain_tx.recipient_address,
    chain_tx.fee,
    chain_tx.confirmed_at,
    coin.symbol::character varying AS symbol,
    movement.amount            AS wallet_amount,
    movement.event_time,
    movement.block_position
  FROM public.wallet_movements AS movement
 CROSS JOIN LATERAL (
       SELECT chain_tx.tx_hash, chain_tx.state, chain_tx.current_confirmation_count,
              chain_tx.required_confirmation_count, chain_tx.remaining_confirmation_count, chain_tx.progress_percent,
              chain_tx.scanner_stale,
              chain_tx.sender_address, chain_tx.recipient_address, chain_tx.fee, chain_tx.confirmed_at
         FROM public.chain_transactions AS chain_tx WHERE chain_tx.id = movement.chain_transaction_id
       OFFSET 0) AS chain_tx
  JOIN public.chain_assets AS asset ON asset.id = movement.chain_asset_id
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id;
GRANT SELECT ON TABLE public.wallet_transactions TO fiatless_admin;
CREATE VIEW public.customer_payments AS
SELECT movement.wallet_id::text || ':' || movement.chain_asset_id::text || ':' || movement.chain_transaction_id::text AS id,
       deposit.id          AS deposit_wallet_id,
       deposit.external_id AS customer,
       deposit.address     AS deposit_address,
       deposit.blockchain_id, movement.chain_asset_id, movement.chain_transaction_id, payment.tx_hash,
       coin.symbol::character varying AS symbol,
       movement.amount,
       payment.state, payment.current_confirmation_count, payment.required_confirmation_count,
       payment.remaining_confirmation_count, payment.progress_percent,
       payment.scanner_stale,
       payment.sender_address, movement.event_time, movement.block_position,
       payment.confirmed_at
  FROM public.wallet_movements AS movement
  -- The network is the deposit's (its wallet's): the movements' network index ANDed into each customer's movements
  -- read all of the network's once per customer on absent statistics.
  JOIN public.deposit_wallets AS deposit ON deposit.wallet_id = movement.wallet_id
  -- The asset the customer's address accepts, by key, as the pending arm reads it: joined, statistics on one table of
  -- the join and none on the others read every accepted asset once per movement.
 CROSS JOIN LATERAL (
       SELECT requested.blockchain_id FROM public.deposit_wallet_accepted_assets AS requested
        WHERE requested.deposit_wallet_id = deposit.id AND requested.chain_asset_id = movement.chain_asset_id
       OFFSET 0) AS requested
  JOIN public.chain_assets AS asset ON asset.id = movement.chain_asset_id
 CROSS JOIN LATERAL (
       SELECT payment.id, payment.blockchain_id, payment.tx_hash, payment.state, payment.current_confirmation_count,
              payment.required_confirmation_count, payment.remaining_confirmation_count, payment.progress_percent,
              payment.scanner_stale,
              payment.sender_address, payment.confirmed_at
         FROM public.chain_transactions AS payment WHERE payment.id = movement.chain_transaction_id
       OFFSET 0) AS payment
 CROSS JOIN LATERAL (
       SELECT COALESCE((
		SELECT verdict.sent_by_own_wallet FROM own_spend_verdicts AS verdict
		 WHERE verdict.chain_transaction_id = payment.id AND verdict.chain_asset_id = asset.id
		   AND payment.state = 'confirmed'),
		((EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = payment.sender_address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(payment.sender_address))))
		OR (payment.sender_address IS NULL AND EXISTS (
			SELECT 1 FROM chain_events AS spent_event
			 CROSS JOIN LATERAL (
			       SELECT spent.address, spent.amount, spent.blockchain_id FROM chain_effects AS spent
			        WHERE spent.event_id = spent_event.id
			       OFFSET 0) AS spent
			 WHERE spent_event.chain_transaction_id = payment.id
			   AND spent.blockchain_id = spent_event.blockchain_id AND spent.amount < 0
			   AND (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spent.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spent.address))))))
		OR EXISTS (
			SELECT 1 FROM (
			       SELECT spent.address FROM chain_events AS spent_event
			        CROSS JOIN LATERAL (
			              SELECT spent.address, spent.amount, spent.blockchain_id, spent.chain_asset_id
			                FROM chain_effects AS spent
			               WHERE spent.event_id = spent_event.id
			              OFFSET 0) AS spent
			        WHERE spent_event.chain_transaction_id = payment.id
			          AND spent.blockchain_id = spent_event.blockchain_id AND spent.chain_asset_id = asset.id
			          AND spent_event.status <> 'orphaned'
			        GROUP BY spent.address
			       HAVING sum(spent.amount) < 0) AS spender
			 WHERE (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spender.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spender.address))))))) AS own
       OFFSET 0) AS judged
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
 WHERE movement.amount > 0 AND requested.blockchain_id = deposit.blockchain_id
   AND payment.state NOT IN ('detected', 'confirming') AND NOT judged.own
UNION ALL
SELECT deposit.wallet_id::text || ':' || asset.id::text || ':' || payment.id::text,
       deposit.id, deposit.external_id, deposit.address,
       payment.blockchain_id, asset.id, payment.id, payment.tx_hash,
       coin.symbol::character varying, paid.amount,
       payment.state, payment.current_confirmation_count, payment.required_confirmation_count,
       payment.remaining_confirmation_count, payment.progress_percent,
       payment.scanner_stale,
       payment.sender_address, paid.event_time, paid.block_position, payment.confirmed_at
  FROM public.chain_transactions AS payment
 CROSS JOIN LATERAL (
       SELECT moved.chain_asset_id, ((EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = payment.sender_address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(payment.sender_address))))
		OR (payment.sender_address IS NULL AND EXISTS (
			SELECT 1 FROM chain_events AS spent_event
			 CROSS JOIN LATERAL (
			       SELECT spent.address, spent.amount, spent.blockchain_id FROM chain_effects AS spent
			        WHERE spent.event_id = spent_event.id
			       OFFSET 0) AS spent
			 WHERE spent_event.chain_transaction_id = payment.id
			   AND spent.blockchain_id = spent_event.blockchain_id AND spent.amount < 0
			   AND (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spent.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spent.address))))))
		OR EXISTS (
			SELECT 1 FROM (
			       SELECT spent.address FROM chain_events AS spent_event
			        CROSS JOIN LATERAL (
			              SELECT spent.address, spent.amount, spent.blockchain_id, spent.chain_asset_id
			                FROM chain_effects AS spent
			               WHERE spent.event_id = spent_event.id
			              OFFSET 0) AS spent
			        WHERE spent_event.chain_transaction_id = payment.id
			          AND spent.blockchain_id = spent_event.blockchain_id AND spent.chain_asset_id = moved.chain_asset_id
			          AND spent_event.status <> 'orphaned'
			        GROUP BY spent.address
			       HAVING sum(spent.amount) < 0) AS spender
			 WHERE (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spender.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spender.address)))))) AS own
         FROM (SELECT DISTINCT effect.chain_asset_id
                 FROM public.chain_events AS event
                CROSS JOIN LATERAL (
                      SELECT effect.chain_asset_id FROM public.chain_effects AS effect WHERE effect.event_id = event.id
                      OFFSET 0) AS effect
                WHERE event.chain_transaction_id = payment.id) AS moved
       OFFSET 0) AS judged
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = payment.blockchain_id
  JOIN public.chain_assets AS asset ON asset.id = judged.chain_asset_id
 CROSS JOIN LATERAL (
       SELECT deposit.id AS deposit_wallet_id,
              COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0) AS amount,
              max(event.event_time) AS event_time, max(event.block_position) AS block_position
         FROM (SELECT event.id, event.status, event.event_time, event.block_position, event.blockchain_id
                 FROM public.chain_events AS event WHERE event.chain_transaction_id = payment.id
               OFFSET 0) AS event
        CROSS JOIN LATERAL (
              SELECT effect.amount, effect.address, effect.chain_asset_id, effect.kind, effect.blockchain_id
                FROM public.chain_effects AS effect WHERE effect.event_id = event.id
              OFFSET 0) AS effect
        CROSS JOIN LATERAL (
              SELECT deposit.id, deposit.wallet_id, deposit.address, deposit.blockchain_id
                FROM public.deposit_wallets AS deposit WHERE lower(deposit.address) = lower(effect.address)
              OFFSET 0) AS deposit
        CROSS JOIN LATERAL (
              SELECT requested.blockchain_id FROM public.deposit_wallet_accepted_assets AS requested
               WHERE requested.deposit_wallet_id = deposit.id AND requested.chain_asset_id = judged.chain_asset_id
              OFFSET 0) AS requested
        WHERE NOT judged.own AND event.blockchain_id = payment.blockchain_id
          AND effect.chain_asset_id = judged.chain_asset_id AND effect.kind IN ('balance_delta', 'fee')
          AND effect.blockchain_id = payment.blockchain_id
          AND deposit.blockchain_id = payment.blockchain_id AND deposit.wallet_id IS NOT NULL
          AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address) ELSE deposit.address END
          AND requested.blockchain_id = deposit.blockchain_id
        GROUP BY deposit.id
       HAVING COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0) > 0) AS paid
  JOIN public.deposit_wallets AS deposit ON deposit.id = paid.deposit_wallet_id
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
 WHERE payment.state IN ('detected', 'confirming');
GRANT SELECT ON TABLE public.customer_payments TO fiatless_admin;

-- A scanned block is canonical or orphaned, with its hash, parent and time: nothing wrote 'observed' or 'skipped', and
-- finality is an event's, never read off its block. One transaction holds the table's lock to the end anyway, so the
-- NOT NULLs scan it once under it.
DO $blocks$
BEGIN
    IF EXISTS (SELECT 1 FROM public.chain_blocks
                WHERE status NOT IN ('canonical', 'orphaned')
                   OR block_hash IS NULL OR parent_hash IS NULL OR block_time IS NULL) THEN
        RAISE EXCEPTION 'a chain block is observed or skipped, or lacks its hash, parent or time'
            USING ERRCODE = '55000', CONSTRAINT = 'trim_refused_partial_chain_block';
    END IF;
END;
$blocks$;
DROP INDEX public.uq_chain_blocks_skipped_identity;
DROP INDEX public.uq_chain_blocks_canonical_position;
ALTER TABLE public.chain_blocks
    DROP CONSTRAINT chain_blocks_finality_check,
    DROP CONSTRAINT chain_blocks_status_check,
    DROP CONSTRAINT ck_chain_blocks_hash,
    DROP COLUMN finality,
    ALTER COLUMN block_hash SET NOT NULL,
    ALTER COLUMN parent_hash SET NOT NULL,
    ALTER COLUMN block_time SET NOT NULL,
    ADD CONSTRAINT chain_blocks_status_check CHECK (((status)::text = ANY (ARRAY[('canonical'::character varying)::text, ('orphaned'::character varying)::text]))),
    ADD CONSTRAINT ck_chain_blocks_hash CHECK ((btrim(block_hash) <> ''::text));
CREATE UNIQUE INDEX uq_chain_blocks_canonical_position ON public.chain_blocks USING btree (blockchain_id, "position") WHERE ((status)::text = 'canonical'::text);

-- The allocation worker left with synchronous wallets; its health row reported a lane nothing runs.
DELETE FROM public.task_health WHERE task_name = 'deposit-wallet-allocation';

-- A nonce gap fill's sign time: written once beside its bytes and read by nothing; the audit row dates the request.
CREATE OR REPLACE FUNCTION public.guard_evm_nonce_gap_fill()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'a nonce gap fill is evidence and is never deleted'
            USING ERRCODE = '55000';
    END IF;
    IF TG_OP = 'UPDATE' THEN
        IF (NEW.id, NEW.blockchain_id, NEW.address, NEW.nonce, NEW.withdrawal_id, NEW.requested_by, NEW.reason,
            NEW.audit_event_id, NEW.created_at)
           IS DISTINCT FROM
           (OLD.id, OLD.blockchain_id, OLD.address, OLD.nonce, OLD.withdrawal_id, OLD.requested_by, OLD.reason,
            OLD.audit_event_id, OLD.created_at) OR
           (OLD.status <> 'requested' AND (NEW.tx_hash, NEW.signed_transaction_bytes)
               IS DISTINCT FROM (OLD.tx_hash, OLD.signed_transaction_bytes)) OR
           (OLD.status IN ('filled', 'refused') AND NEW IS DISTINCT FROM OLD) THEN
            RAISE EXCEPTION 'a nonce gap fill changes only its status, once signed never its bytes'
                USING ERRCODE = '55000';
        END IF;
        IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
            (OLD.status = 'requested' AND NEW.status IN ('signed', 'refused')) OR
            (OLD.status = 'signed' AND NEW.status = 'filled')) THEN
            RAISE EXCEPTION 'invalid nonce gap fill transition % -> %', OLD.status, NEW.status
                USING ERRCODE = '23514';
        END IF;
    END IF;
    IF (TG_OP = 'INSERT' OR (NEW.status = 'signed' AND OLD.status = 'requested')) AND (
        NOT EXISTS (
            SELECT 1
              FROM public.evm_nonce_allocations AS waiting
              JOIN public.signed_transaction_intents AS intent
                ON intent.evm_nonce_allocation_id = waiting.id AND intent.withdrawal_id = waiting.withdrawal_id
             WHERE waiting.withdrawal_id = NEW.withdrawal_id
               AND waiting.blockchain_id = NEW.blockchain_id
               AND waiting.address = NEW.address
               AND waiting.nonce > NEW.nonce
               AND waiting.status IN ('broadcast', 'reconciliation_required')) OR
        EXISTS (
            SELECT 1
              FROM public.evm_nonce_allocations AS ours
              JOIN public.signed_transaction_intents AS intent
                ON intent.evm_nonce_allocation_id = ours.id AND intent.withdrawal_id = ours.withdrawal_id
             WHERE ours.blockchain_id = NEW.blockchain_id AND ours.address = NEW.address
               AND ours.nonce = NEW.nonce)) THEN
        RAISE EXCEPTION 'a nonce gap fill takes only a nonce never signed by the gateway, below a waiting payout'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;
ALTER TABLE public.evm_nonce_gap_fills
    DROP CONSTRAINT ck_evm_nonce_gap_fills_lifecycle,
    DROP COLUMN signed_at,
    ADD CONSTRAINT ck_evm_nonce_gap_fills_lifecycle CHECK ((((status = 'requested'::text) AND (refusal_code IS NULL) AND (tx_hash IS NULL) AND (signed_transaction_bytes IS NULL)) OR ((status = ANY (ARRAY['signed'::text, 'filled'::text])) AND (refusal_code IS NULL) AND (tx_hash IS NOT NULL) AND (tx_hash ~ '^0x[0-9a-f]{64}$'::text) AND (signed_transaction_bytes IS NOT NULL)) OR ((status = 'refused'::text) AND (refusal_code IS NOT NULL) AND (refusal_code ~ '^[a-z][a-z_]{0,99}$'::text) AND (tx_hash IS NULL) AND (signed_transaction_bytes IS NULL))));

-- A recovery's acceptance and decisions keep their actor and reason on their audit rows; the copies on the hold, the
-- floor's and the reading's and decision's own times had no reader.
ALTER TABLE public.recovery_holds
    DROP CONSTRAINT ck_recovery_holds_acceptance,
    DROP COLUMN accepted_by,
    DROP COLUMN accept_reason,
    DROP COLUMN accept_audit_event_id,
    ADD CONSTRAINT ck_recovery_holds_acceptance CHECK (((accepted_at IS NULL) OR (accepted_at >= opened_at)));
ALTER TABLE public.recovery_index_floors DROP COLUMN set_at;
ALTER TABLE public.recovery_nonce_readings DROP COLUMN read_at;
ALTER TABLE public.recovery_outflow_decisions DROP COLUMN decided_at;

-- No console write sets an operator's update time, and nothing reads it.
ALTER TABLE public.admin_users DROP COLUMN updated_at;

COMMIT;
