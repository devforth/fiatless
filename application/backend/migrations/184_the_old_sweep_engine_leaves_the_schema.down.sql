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

-- Rollback: version 183's schema, generated from its pg_dump. No lock block: the old engine's tables come back below,
-- and nothing writes them. The evidence guard is the previous head's. A restored column lands at its table's end.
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

SET LOCAL check_function_bodies = false;


ALTER TABLE public.withdrawals
    DROP CONSTRAINT ck_withdrawals_payout_external_id;

ALTER TABLE public.evm_nonce_allocations
    DROP CONSTRAINT ck_evm_nonce_allocations_lifecycle,
    ADD COLUMN terminal_at timestamp(6) with time zone,
    ADD COLUMN metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    ADD CONSTRAINT ck_evm_nonce_allocations_lifecycle CHECK (((((status)::text = 'allocated'::text) AND (signed_at IS NULL) AND (broadcast_at IS NULL) AND (terminal_at IS NULL)) OR (((status)::text = 'signed'::text) AND (signed_at IS NOT NULL) AND (broadcast_at IS NULL) AND (terminal_at IS NULL)) OR ((status IN ('broadcast', 'reconciliation_required')) AND (signed_at IS NOT NULL) AND (terminal_at IS NULL)) OR (((status)::text = 'confirmed'::text) AND (signed_at IS NOT NULL) AND (broadcast_at IS NOT NULL) AND (terminal_at IS NOT NULL)) OR (((status)::text = 'replaced'::text) AND (signed_at IS NOT NULL) AND (terminal_at IS NOT NULL)))),
    ADD CONSTRAINT evm_nonce_allocations_check2 CHECK (((terminal_at IS NULL) OR (terminal_at >= COALESCE(broadcast_at, signed_at, created_at)))),
    ADD CONSTRAINT evm_nonce_allocations_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text));

ALTER TABLE public.evm_account_nonce_states
    DROP CONSTRAINT ck_evm_account_nonce_states_address,
    ADD COLUMN observed_pending_nonce numeric NOT NULL,
    ADD COLUMN observed_at timestamp(6) with time zone NOT NULL,
    ADD COLUMN observed_block_position bigint,
    ADD COLUMN metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    ADD CONSTRAINT ck_evm_account_nonce_states_address CHECK ((((address ~ '^0x[0-9a-f]{40}$'::text) OR (address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (address <> '0x0000000000000000000000000000000000000000'::text) AND (address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (address <> '11111111111111111111111111111111'::text) AND (address <> '1nc1nerator11111111111111111111111111111111'::text) AND (address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    ADD CONSTRAINT ck_evm_account_nonce_states_observed CHECK (((observed_pending_nonce >= (0)::numeric) AND (trunc(observed_pending_nonce) = observed_pending_nonce) AND (observed_pending_nonce <= '18446744073709551615'::numeric) AND (next_nonce >= observed_pending_nonce))),
    ADD CONSTRAINT evm_account_nonce_states_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    ADD CONSTRAINT evm_account_nonce_states_observed_block_position_check CHECK ((observed_block_position >= 0));

ALTER TABLE public.lane_item_quarantine
    DROP CONSTRAINT ck_lane_item_quarantine_lane,
    DROP CONSTRAINT ck_lane_item_quarantine_times,
    ADD COLUMN status text NOT NULL,
    ADD COLUMN last_failed_at timestamp with time zone NOT NULL,
    ADD CONSTRAINT ck_lane_item_quarantine_attention CHECK (((status = 'operator_attention'::text) = (quarantined_at IS NOT NULL))),
    ADD CONSTRAINT ck_lane_item_quarantine_lane CHECK ((lane = ANY (ARRAY['payout'::text, 'reconciliation'::text, 'sweep_reconciliation'::text, 'sweep_planning'::text, 'sweep_item'::text, 'history'::text]))),
    ADD CONSTRAINT ck_lane_item_quarantine_status CHECK ((status = ANY (ARRAY['counting'::text, 'operator_attention'::text]))),
    ADD CONSTRAINT ck_lane_item_quarantine_times CHECK (((last_failed_at >= first_failed_at) AND ((quarantined_at IS NULL) OR (quarantined_at >= first_failed_at))));

ALTER TABLE public.outbound_canonical_reorg_cases
    DROP CONSTRAINT ck_outbound_canonical_reorg_case_lifecycle,
    DROP CONSTRAINT outbound_canonical_reorg_cases_status_check,
    ADD COLUMN evm_nonce_allocation_id uuid,
    ADD COLUMN reason_code character varying(100) DEFAULT 'canonical_chain_reorg'::character varying NOT NULL,
    ADD COLUMN detected_at timestamp(6) with time zone NOT NULL,
    ADD COLUMN operator_attention_at timestamp(6) with time zone,
    ADD COLUMN superseded_audit_event_id uuid,
    ADD CONSTRAINT ck_outbound_canonical_reorg_case_lifecycle CHECK ((((superseded_reason_code IS NULL) AND (superseded_audit_event_id IS NULL) AND ((((status)::text = 'open'::text) AND (reappeared_at IS NULL) AND (operator_attention_at IS NULL) AND (resolved_at IS NULL)) OR (((status)::text = 'reappeared'::text) AND (reappeared_at IS NOT NULL) AND (operator_attention_at IS NULL) AND (resolved_at IS NULL)) OR (((status)::text = 'operator_attention'::text) AND (operator_attention_at IS NOT NULL) AND (resolved_at IS NULL)) OR (((status)::text = 'resolved'::text) AND (resolved_at IS NOT NULL) AND (reappeared_at IS NOT NULL) AND (operator_attention_at IS NULL)))) OR (((status)::text = 'resolved'::text) AND (resolved_at IS NOT NULL) AND (reappeared_at IS NULL) AND (superseded_reason_code IS NOT NULL) AND ((superseded_reason_code)::text ~ '^[a-z][a-z0-9_]*$'::text) AND (superseded_audit_event_id IS NOT NULL)))),
    ADD CONSTRAINT outbound_canonical_reorg_cases_check CHECK ((detected_at >= (created_at - '00:10:00'::interval))),
    ADD CONSTRAINT outbound_canonical_reorg_cases_check1 CHECK (((reappeared_at IS NULL) OR (reappeared_at >= detected_at))),
    ADD CONSTRAINT outbound_canonical_reorg_cases_check2 CHECK (((operator_attention_at IS NULL) OR (operator_attention_at >= detected_at))),
    ADD CONSTRAINT outbound_canonical_reorg_cases_check3 CHECK (((resolved_at IS NULL) OR (resolved_at >= detected_at))),
    ADD CONSTRAINT outbound_canonical_reorg_cases_reason_code_check CHECK (((reason_code)::text = 'canonical_chain_reorg'::text)),
    ADD CONSTRAINT outbound_canonical_reorg_cases_status_check CHECK (((status)::text = ANY (ARRAY[('open'::character varying)::text, ('reappeared'::character varying)::text, ('operator_attention'::character varying)::text, ('resolved'::character varying)::text])));

ALTER TABLE public.sweep_verdicts
    ADD COLUMN withdrawal_id uuid;

CREATE FUNCTION public.allocate_evm_sweep_account_nonce() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $_$
DECLARE
    current_nonce NUMERIC;
    current_version BIGINT;
    execution_status TEXT;
    execution_item_id UUID;
    execution_fee_reservation_id UUID;
    execution_address TEXT;
    current_execution_fence BIGINT;
    current_execution_owner TEXT;
    current_lease_expires_at TIMESTAMPTZ;
    uses_account_nonce BOOLEAN;
BEGIN
    IF NEW.status <> 'allocated' THEN
        RAISE EXCEPTION 'new EVM sweep nonce allocation must start allocated'
            USING ERRCODE = '23514';
    END IF;

    SELECT execution.status, execution.evm_sweep_item_id,
           execution.fee_reservation_id, execution.source_address,
           execution.lease_fencing_token, execution.lease_owner,
           execution.lease_expires_at
      INTO execution_status, execution_item_id,
           execution_fee_reservation_id, execution_address,
           current_execution_fence, current_execution_owner,
           current_lease_expires_at
      FROM public.evm_sweep_leg_executions AS execution
     WHERE execution.id = NEW.evm_sweep_leg_execution_id
       AND execution.blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR execution_status <> 'signing' OR
       current_execution_fence IS DISTINCT FROM NEW.execution_fencing_token OR
       current_execution_owner IS DISTINCT FROM NEW.allocated_by OR
       current_lease_expires_at IS NULL OR
       current_lease_expires_at <= clock_timestamp() THEN
        RAISE EXCEPTION 'EVM sweep nonce allocation was attempted by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;
    IF execution_address IS DISTINCT FROM NEW.address THEN
        RAISE EXCEPTION 'EVM sweep nonce address differs from its execution source'
            USING ERRCODE = '23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
         WHERE reservation.id = execution_fee_reservation_id
           AND reservation.evm_sweep_item_id = execution_item_id
           AND reservation.blockchain_id = NEW.blockchain_id
           AND reservation.status = 'active'
    ) THEN
        RAISE EXCEPTION 'EVM sweep nonce allocation requires its active fee reservation'
            USING ERRCODE = '40001';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM public.active_evm_address_lanes AS lane
         WHERE lane.blockchain_id = NEW.blockchain_id
           AND lane.address = NEW.address
           AND lane.owner_kind = 'sweep'
           AND lane.owner_id = execution_item_id
    ) THEN
        RAISE EXCEPTION 'EVM sweep nonce allocation no longer owns its address lane'
            USING ERRCODE = '23505',
                  CONSTRAINT = 'uq_evm_outbound_address_lane';
    END IF;

    SELECT next_nonce, version
      INTO current_nonce, current_version
      FROM public.evm_account_nonce_states
     WHERE id = NEW.nonce_state_id
       AND blockchain_id = NEW.blockchain_id
       AND address = NEW.address
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM nonce state identity does not match sweep allocation'
            USING ERRCODE = '23503';
    END IF;

    -- The address shape is the protocol discriminator, and it is the same value
    -- the CHECK constraints key on, so the two can never disagree.
    uses_account_nonce := NEW.address ~ '^0x[0-9a-f]{40}$';

    IF uses_account_nonce THEN
        IF current_nonce >= 18446744073709551615::numeric THEN
            RAISE EXCEPTION 'EVM account nonce exhausted uint64 range'
                USING ERRCODE = '22003';
        END IF;
        NEW.nonce := current_nonce;
    ELSE
        NEW.nonce := NULL;
    END IF;
    NEW.allocation_fencing_token := current_version + 1;

    UPDATE public.evm_account_nonce_states
       SET next_nonce = CASE
               WHEN uses_account_nonce THEN current_nonce + 1
               ELSE next_nonce
           END,
           version = current_version + 1,
           updated_at = clock_timestamp()
     WHERE id = NEW.nonce_state_id
       AND version = current_version;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM nonce state changed during sweep allocation'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$_$;


ALTER FUNCTION public.allocate_evm_sweep_account_nonce() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.assert_evm_sweep_broadcast_state_consistency(checked_execution_id uuid) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    execution_status TEXT;
    intent_id UUID;
    allocation_status TEXT;
    initial_attempt_status TEXT;
    case_id UUID;
    case_status TEXT;
    case_fence BIGINT;
    -- Named distinctly from evm_sweep_reconciliation_cases.resolution_code so
    -- plpgsql cannot resolve the SELECT list ambiguously (SQLSTATE 42702).
    case_resolution_code TEXT;
    has_unresolved_reorg_case BOOLEAN;
BEGIN
    IF checked_execution_id IS NULL THEN
        RAISE EXCEPTION 'EVM sweep broadcast consistency requires an execution'
            USING ERRCODE = '23503';
    END IF;

    SELECT status
      INTO execution_status
      FROM public.evm_sweep_leg_executions
     WHERE id = checked_execution_id;
    IF NOT FOUND THEN
        RETURN;
    END IF;

    SELECT intent.id, allocation.status
      INTO intent_id, allocation_status
      FROM public.evm_sweep_signed_transaction_intents AS intent
      JOIN public.evm_sweep_nonce_allocations AS allocation
        ON allocation.id = intent.evm_sweep_nonce_allocation_id
       AND allocation.evm_sweep_leg_execution_id =
           intent.evm_sweep_leg_execution_id
       AND allocation.blockchain_id = intent.blockchain_id
     WHERE intent.evm_sweep_leg_execution_id = checked_execution_id
     ORDER BY intent.signing_generation DESC
     LIMIT 1;
    IF NOT FOUND THEN
        RETURN;
    END IF;

    IF (
        SELECT count(*)
          FROM public.evm_sweep_signed_transaction_intents
         WHERE evm_sweep_leg_execution_id = checked_execution_id
    ) <> 1 THEN
        RAISE EXCEPTION 'EVM sweep v1 execution requires exactly one immutable signed intent'
            USING ERRCODE = '23514';
    END IF;

    SELECT status
      INTO initial_attempt_status
      FROM public.evm_sweep_broadcast_attempts
     WHERE signed_transaction_intent_id = intent_id
       AND reconciliation_case_id IS NULL;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'signed EVM sweep intent requires one initial durable broadcast attempt'
            USING ERRCODE = '23514';
    END IF;

    SELECT id, status, lease_fencing_token, resolution_code
      INTO case_id, case_status, case_fence, case_resolution_code
      FROM public.evm_sweep_reconciliation_cases
     WHERE signed_transaction_intent_id = intent_id
       AND broadcast_attempt_id IS NOT NULL;

    IF execution_status = 'signing' AND allocation_status = 'signed' THEN
        IF initial_attempt_status <> 'started' OR case_id IS NOT NULL THEN
            RAISE EXCEPTION 'prepared EVM sweep state requires one started initial attempt and no reconciliation'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status = 'broadcast' AND
          allocation_status = 'broadcast' THEN
        IF case_id IS NULL THEN
            IF initial_attempt_status <> 'accepted' THEN
                RAISE EXCEPTION 'broadcast EVM sweep state requires its accepted initial attempt'
                    USING ERRCODE = '23514';
            END IF;
        ELSIF case_status <> 'resolved' OR
              initial_attempt_status NOT IN ('rejected','ambiguous') OR
              EXISTS (
                  SELECT 1
                    FROM public.evm_sweep_broadcast_attempts AS attempt
                   WHERE attempt.signed_transaction_intent_id = intent_id
                     AND attempt.status = 'started'
              ) OR (
                  case_resolution_code = 'rebroadcast_accepted' AND NOT EXISTS (
                      SELECT 1
                        FROM public.evm_sweep_broadcast_attempts AS attempt
                       WHERE attempt.reconciliation_case_id = case_id
                         AND attempt.status = 'accepted'
                  )
              ) OR (
                  case_resolution_code = 'observed_exact_transaction' AND EXISTS (
                      SELECT 1
                        FROM public.evm_sweep_broadcast_attempts AS attempt
                       WHERE attempt.reconciliation_case_id = case_id
                         AND attempt.status = 'accepted'
                  )
              ) THEN
            RAISE EXCEPTION 'resolved EVM sweep broadcast state does not match its exact attempt evidence'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status IN ('settled','reorg_pending') AND
          allocation_status = 'confirmed' THEN
        IF NOT EXISTS (
            SELECT 1
              FROM public.evm_sweep_transaction_links AS link
             WHERE link.evm_sweep_leg_execution_id = checked_execution_id
               AND link.signed_transaction_intent_id = intent_id
        ) THEN
            RAISE EXCEPTION 'settled EVM sweep execution requires its canonical transaction link'
                USING ERRCODE = '23514';
        END IF;
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'settled EVM sweep execution cannot retain a started attempt'
                USING ERRCODE = '23514';
        END IF;
        -- The transaction reached the chain either through an accepted send or
        -- through a reconciliation that observed the exact persisted bytes.
        IF NOT EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'accepted'
        ) AND COALESCE(case_status, '') <> 'resolved' THEN
            RAISE EXCEPTION 'settled EVM sweep execution requires accepted or resolved send evidence'
                USING ERRCODE = '23514';
        END IF;
        -- Settlement and its reorg overlay are one fact, not two: a leg is
        -- settled only while no case disputes it, and reorg_pending only while
        -- one does.
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_canonical_reorg_cases AS reorg
             WHERE reorg.evm_sweep_leg_execution_id = checked_execution_id
               AND reorg.status <> 'resolved'
        ) INTO has_unresolved_reorg_case;
        IF execution_status = 'reorg_pending' AND NOT has_unresolved_reorg_case THEN
            RAISE EXCEPTION 'reorg_pending EVM sweep execution requires an unresolved canonical reorg case'
                USING ERRCODE = '23514';
        END IF;
        IF execution_status = 'settled' AND has_unresolved_reorg_case THEN
            RAISE EXCEPTION 'settled EVM sweep execution cannot carry an unresolved canonical reorg case'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status = 'reconciliation_required' AND
          allocation_status = 'reconciliation_required' THEN
        IF initial_attempt_status NOT IN ('rejected','ambiguous') OR
           case_id IS NULL OR
           case_status NOT IN (
               'pending','running','retry','operator_attention'
           ) OR EXISTS (
               SELECT 1
                 FROM public.evm_sweep_broadcast_attempts AS attempt
                WHERE attempt.signed_transaction_intent_id = intent_id
                  AND attempt.status = 'accepted'
           ) OR EXISTS (
               SELECT 1
                 FROM public.evm_sweep_broadcast_attempts AS attempt
                WHERE attempt.signed_transaction_intent_id = intent_id
                  AND attempt.status = 'started'
                  AND NOT (
                      case_status = 'running' AND
                      attempt.reconciliation_case_id = case_id AND
                      attempt.reconciliation_fencing_token = case_fence
                  )
           ) THEN
            RAISE EXCEPTION 'EVM sweep reconciliation state does not match its terminal/root and current-fence evidence'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status = 'operator_attention' THEN
        -- Parking is the state whose whole purpose is that a human decides what
        -- happened, so the schema deliberately does not constrain why the
        -- allocation sits where it does. What must still hold is that nothing is
        -- in flight: a started attempt on a parked execution would be a send
        -- that no worker owns.
        --
        -- Before this branch existed, every terminal-park arm the leg guard
        -- allowed — from signing, broadcast, reconciliation_required, and now
        -- reorg_pending — was unreachable for any execution that had reached a
        -- signed intent, because such a pairing fell through to the split-state
        -- exception below.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'EVM sweep execution parked for an operator cannot retain a started attempt'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status = 'expired_unsent' AND
          allocation_status = 'expired_unsent' THEN
        -- The leg guard already proved the expiration passed with the bytes
        -- off-chain. What this barrier adds is that the evidence trail is
        -- consistent at commit: nothing in flight, and no settlement claim.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'an expired-unsent sweep execution cannot retain a started attempt'
                USING ERRCODE = '23514';
        END IF;
        -- A link to a transaction a rewind reverted claims nothing: the leg guard proved those bytes off the chain.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_transaction_links AS link
              JOIN public.chain_transactions AS linked
                ON linked.id = link.chain_transaction_id
               AND linked.blockchain_id = link.blockchain_id
             WHERE link.evm_sweep_leg_execution_id = checked_execution_id
               AND linked.state <> 'reverted'
        ) THEN
            RAISE EXCEPTION 'an expired-unsent sweep execution cannot carry a canonical transaction link'
                USING ERRCODE = '23514';
        END IF;
        -- Bytes that can never land leave nothing to reconcile: the exit closes the leg's case with it.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_reconciliation_cases AS reconciliation
             WHERE reconciliation.evm_sweep_leg_execution_id = checked_execution_id
               AND reconciliation.status <> 'resolved'
        ) THEN
            RAISE EXCEPTION 'an expired-unsent sweep execution cannot keep an open reconciliation case'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'EVM sweep execution, nonce allocation, attempt, and reconciliation states are split'
            USING ERRCODE = '23514';
    END IF;
END;
$$;


ALTER FUNCTION public.assert_evm_sweep_broadcast_state_consistency(checked_execution_id uuid) OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.assert_evm_sweep_execution_parent_consistency(checked_session_id uuid) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF checked_session_id IS NULL THEN
        RAISE EXCEPTION 'EVM sweep execution consistency requires a session'
            USING ERRCODE = '23503';
    END IF;
    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_leg_executions AS execution
          JOIN public.evm_sweep_items AS item
            ON item.id = execution.evm_sweep_item_id
           AND item.session_id = execution.session_id
          JOIN public.evm_sweep_sessions AS session
            ON session.id = execution.session_id
          JOIN public.evm_sweep_fee_reservations AS reservation
            ON reservation.id = execution.fee_reservation_id
           AND reservation.evm_sweep_item_id = execution.evm_sweep_item_id
         WHERE execution.session_id = checked_session_id
           AND (
               (
                   execution.status = 'cancelled' AND NOT (
                       session.status = 'cancelled' AND
                       item.status = 'cancelled' AND
                       reservation.status = 'released'
                   )
               ) OR (
                   -- Two legs share one hold, so the first to settle leaves it
                   -- active: it is still paying for the second. Which of the
                   -- two states is correct is decided below, by counting the
                   -- fees actually charged against it — and the item follows
                   -- the hold, reserved while it is active and settled once it
                   -- is consumed.
                   execution.status IN ('settled','reorg_pending') AND NOT (
                       session.status = 'planned' AND (
                           (
                               item.status IN ('reserved','settled') AND
                               reservation.status IN ('active','consumed')
                           ) OR (
                               -- MIGRATION 81. A SIBLING leg on this hold
                               -- expired unsent, which ends the plan: the item
                               -- leaves the lane skipped and the hold goes back
                               -- to the project. This leg is not being rewritten
                               -- and its spend is not being forgotten -- the fee
                               -- it charged is an immutable
                               -- evm_sweep_fee_settlements row, and the money
                               -- itself is a network_fee posting canonical
                               -- ingestion wrote against the same transaction.
                               -- The reservation released around them is a
                               -- MAXIMUM that was never reached, not the fee.
                               --
                               -- Without this arm the two-leg TRC-20 flow had no
                               -- ending at all: a settled gas top-up whose token
                               -- leg expired unsent could not have its hold
                               -- released, so migration 61 refused to complete
                               -- the session, so no second session could open
                               -- for that asset, so the asset stopped being
                               -- swept -- for every other wallet too, on one
                               -- wedged item.
                               item.status = 'skipped' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code IN
                                   ('expired_without_inclusion','rejected_before_send') AND
                               EXISTS (
                                   SELECT 1
                                     FROM public.evm_sweep_leg_executions AS sibling
                                    WHERE sibling.fee_reservation_id =
                                              execution.fee_reservation_id
                                      AND sibling.id <> execution.id
                                      AND sibling.status = 'expired_unsent'
                               )
                           ) OR (
                               -- MIGRATION 112. The same ending as migration 81's
                               -- arm above, reached the only way EVM can reach it:
                               -- a SIBLING leg on this hold exhausted its
                               -- preparation attempts and was escalated. EVM
                               -- cannot use the expired_unsent arm at all, because
                               -- an EVM transaction has no expiration to prove
                               -- non-inclusion from.
                               --
                               -- This settled leg is not rewritten and its spend is
                               -- not forgotten: its fee is an immutable
                               -- evm_sweep_fee_settlements row and the money is a
                               -- network_fee posting. The reservation released
                               -- around them is a MAXIMUM never reached.
                               item.status = 'skipped' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'preparation_attempts_exhausted' AND
                               EXISTS (
                                   SELECT 1
                                     FROM public.evm_sweep_leg_executions AS sibling
                                    WHERE sibling.fee_reservation_id =
                                              execution.fee_reservation_id
                                      AND sibling.id <> execution.id
                                      AND sibling.status = 'operator_attention'
                                      AND sibling.attention_reason_code = 'preparation_attempts_exhausted'
                               )
                           ) OR (
                               -- Version 53: a SIBLING leg's nonce was taken by another transaction.
                               item.status = 'skipped' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'nonce_consumed_elsewhere' AND
                               EXISTS (
                                   SELECT 1
                                     FROM public.evm_sweep_leg_executions AS sibling
                                    WHERE sibling.fee_reservation_id =
                                              execution.fee_reservation_id
                                      AND sibling.id <> execution.id
                                      AND sibling.status = 'operator_attention'
                                      AND sibling.attention_reason_code = 'nonce_consumed_elsewhere'
                               )
                           )
                       )
                   )
               ) OR (
                   -- A parked execution keeps whichever hold state it held when
                   -- it parked: consumed if it had already settled, active if it
                   -- never got that far. Which one is not the schema's business
                   -- once a human owns the row, but it must still be one of them.
                   execution.status = 'operator_attention' AND NOT (
                       session.status = 'planned' AND (
                           (
                               item.status IN ('reserved','settled') AND
                               reservation.status IN ('active','consumed')
                           ) OR (
                               -- MIGRATION 112's exit. An execution escalated
                               -- because its preparation attempts ran out has given
                               -- its hold back and skipped its item, the same shape
                               -- the expired_unsent arm takes. Narrowed to that
                               -- exact attention code, and all three codes must
                               -- agree, so no other operator_attention case is
                               -- relaxed by this.
                               execution.attention_reason_code = 'preparation_attempts_exhausted' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'preparation_attempts_exhausted' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'preparation_attempts_exhausted'
                           ) OR (
                               -- Version 43: a gas top-up that executed and failed on chain ends its
                               -- plan the same way; the fee it paid is its own settlement row.
                               execution.kind = 'gas_top_up' AND
                               execution.attention_reason_code = 'protocol_execution_failed' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'gas_top_up_failed' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'gas_top_up_failed'
                           ) OR (
                               -- Version 53: its own nonce was taken by another transaction at a confirmed block.
                               execution.attention_reason_code = 'nonce_consumed_elsewhere' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'nonce_consumed_elsewhere' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'nonce_consumed_elsewhere'
                           ) OR (
                               -- Version 93: a reorged gas top-up the door closed; its item skipped on the proof.
                               execution.kind = 'gas_top_up' AND
                               execution.attention_reason_code = 'closed_by_operator' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'nonce_consumed_elsewhere' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'nonce_consumed_elsewhere'
                           ) OR (
                               -- Version 96: a leg parked before any byte was signed, its plan's evidence stale.
                               execution.attention_reason_code = 'plan_expired_unsigned' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'plan_expired_unsigned' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'plan_expired_unsigned'
                           )
                       )
                   )
               ) OR (
                   -- An expiration that passed with the bytes off-chain
                   -- means the fee was never spent, so the hold must go
                   -- back to the project. The item leaves the active lane
                   -- as skipped: a later session re-observes the balance
                   -- and plans afresh, which is why this is not a retry of
                   -- the same plan at a second signing generation.
                   execution.status = 'expired_unsent' AND NOT (
                       session.status = 'planned' AND
                       item.status = 'skipped' AND
                       reservation.status = 'released' AND
                       reservation.release_reason_code IN ('expired_without_inclusion','rejected_before_send')
                   )
               ) OR (
                   execution.status NOT IN (
                       'cancelled','settled','reorg_pending','operator_attention',
                       'expired_unsent'
                   ) AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status = 'active'
                   )
               ) OR (
                   -- `nonce IS NOT NULL` rather than mere existence: a
                   -- Tron allocation exists to hold the address lane and
                   -- burns no replay slot, so a leg that failed before it
                   -- ever signed is not evidence of a spendable nonce.
                   execution.status = 'failed' AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                          AND allocation.nonce IS NOT NULL
                   )
               ) OR (
                   -- A nonce-bearing execution must never lose its hold. The
                   -- accepted set is active-or-consumed rather than active alone
                   -- so a settled leg that later parked still satisfies it; the
                   -- arms above already pin the exact hold for every status that
                   -- is not parked.
                   execution.status NOT IN (
                       'settled','reorg_pending','expired_unsent'
                   ) AND
                   (session.status <> 'planned' OR
                    item.status NOT IN ('reserved','settled') OR
                    reservation.status NOT IN ('active','consumed')) AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                          AND allocation.nonce IS NOT NULL
                          -- Version 43: except the nonce a failed top-up's own transaction spent.
                          AND NOT (
                              allocation.status = 'confirmed' AND
                              execution.status = 'operator_attention' AND
                              execution.kind = 'gas_top_up' AND
                              execution.attention_reason_code = 'protocol_execution_failed'
                          )
                          -- Version 53: nor one another transaction took, proven on the allocation.
                          AND NOT (
                              allocation.status = 'replaced' AND
                              execution.status = 'operator_attention' AND
                              execution.attention_reason_code = 'nonce_consumed_elsewhere'
                          )
                          -- Version 93: nor a reorged gas top-up's confirmed one; its item skipped on the proof.
                          AND NOT (
                              allocation.status = 'confirmed' AND
                              execution.status = 'operator_attention' AND
                              execution.kind = 'gas_top_up' AND
                              execution.attention_reason_code IN ('nonce_consumed_elsewhere', 'closed_by_operator')
                          )
                   )
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep execution, parent, and fee-hold lifecycle must change atomically before signing'
            USING ERRCODE = '23514';
    END IF;

    -- A hold is consumed exactly when every leg its plan called for has charged
    -- its fee. Both directions matter: consuming early would release money the
    -- remaining leg still has to spend, and leaving it active once every leg
    -- has paid would hold the project's balance down forever.
    --
    -- The count is over fee settlements, not over legs currently in 'settled'.
    -- A settlement record is immutable evidence that money actually left; a
    -- leg's status is not, because a reorg moves a settled leg back out. Keying
    -- on the mutable one would demand that a consumed hold un-consume itself,
    -- which terminal-immutability forbids and which would be wrong anyway —
    -- the fee was really paid.
    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_items AS item
            ON item.id = reservation.evm_sweep_item_id
         WHERE item.session_id = checked_session_id
           AND reservation.status IN ('active','consumed')
           AND (
               reservation.status = 'consumed'
           ) IS DISTINCT FROM (
               (
                   SELECT count(*)
                     FROM public.evm_sweep_fee_settlements AS settlement
                    WHERE settlement.fee_reservation_id = reservation.id
               ) = (
                   CASE
                       WHEN reservation.native_plan_id IS NOT NULL THEN 1
                       ELSE (
                           SELECT count(*)
                             FROM public.evm_sweep_erc20_plan_legs AS leg
                            WHERE leg.erc20_plan_id = reservation.erc20_plan_id
                              AND leg.blockchain_id = reservation.blockchain_id
                       )
                   END
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee hold is consumed exactly when every planned leg has charged its fee'
            USING ERRCODE = '23514';
    END IF;
END;
$$;


ALTER FUNCTION public.assert_evm_sweep_execution_parent_consistency(checked_session_id uuid) OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.assert_evm_sweep_item_execution_parent_consistency(checked_session_id uuid, checked_item_id uuid) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    IF checked_session_id IS NULL THEN
        RAISE EXCEPTION 'EVM sweep execution consistency requires a session'
            USING ERRCODE = '23503';
    END IF;
    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_leg_executions AS execution
          JOIN public.evm_sweep_items AS item
            ON item.id = execution.evm_sweep_item_id
           AND item.session_id = execution.session_id
          JOIN public.evm_sweep_sessions AS session
            ON session.id = execution.session_id
          JOIN public.evm_sweep_fee_reservations AS reservation
            ON reservation.id = execution.fee_reservation_id
           AND reservation.evm_sweep_item_id = execution.evm_sweep_item_id
         WHERE execution.evm_sweep_item_id = checked_item_id
           AND (
               (
                   execution.status = 'cancelled' AND NOT (
                       session.status = 'cancelled' AND
                       item.status = 'cancelled' AND
                       reservation.status = 'released'
                   )
               ) OR (
                   -- Two legs share one hold, so the first to settle leaves it
                   -- active: it is still paying for the second. Which of the
                   -- two states is correct is decided below, by counting the
                   -- fees actually charged against it — and the item follows
                   -- the hold, reserved while it is active and settled once it
                   -- is consumed.
                   execution.status IN ('settled','reorg_pending') AND NOT (
                       session.status = 'planned' AND (
                           (
                               item.status IN ('reserved','settled') AND
                               reservation.status IN ('active','consumed')
                           ) OR (
                               -- MIGRATION 81. A SIBLING leg on this hold
                               -- expired unsent, which ends the plan: the item
                               -- leaves the lane skipped and the hold goes back
                               -- to the project. This leg is not being rewritten
                               -- and its spend is not being forgotten -- the fee
                               -- it charged is an immutable
                               -- evm_sweep_fee_settlements row, and the money
                               -- itself is a network_fee posting canonical
                               -- ingestion wrote against the same transaction.
                               -- The reservation released around them is a
                               -- MAXIMUM that was never reached, not the fee.
                               --
                               -- Without this arm the two-leg TRC-20 flow had no
                               -- ending at all: a settled gas top-up whose token
                               -- leg expired unsent could not have its hold
                               -- released, so migration 61 refused to complete
                               -- the session, so no second session could open
                               -- for that asset, so the asset stopped being
                               -- swept -- for every other wallet too, on one
                               -- wedged item.
                               item.status = 'skipped' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code IN
                                   ('expired_without_inclusion','rejected_before_send') AND
                               EXISTS (
                                   SELECT 1
                                     FROM public.evm_sweep_leg_executions AS sibling
                                    WHERE sibling.fee_reservation_id =
                                              execution.fee_reservation_id
                                      AND sibling.id <> execution.id
                                      AND sibling.status = 'expired_unsent'
                               )
                           ) OR (
                               -- MIGRATION 112. The same ending as migration 81's
                               -- arm above, reached the only way EVM can reach it:
                               -- a SIBLING leg on this hold exhausted its
                               -- preparation attempts and was escalated. EVM
                               -- cannot use the expired_unsent arm at all, because
                               -- an EVM transaction has no expiration to prove
                               -- non-inclusion from.
                               --
                               -- This settled leg is not rewritten and its spend is
                               -- not forgotten: its fee is an immutable
                               -- evm_sweep_fee_settlements row and the money is a
                               -- network_fee posting. The reservation released
                               -- around them is a MAXIMUM never reached.
                               item.status = 'skipped' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'preparation_attempts_exhausted' AND
                               EXISTS (
                                   SELECT 1
                                     FROM public.evm_sweep_leg_executions AS sibling
                                    WHERE sibling.fee_reservation_id =
                                              execution.fee_reservation_id
                                      AND sibling.id <> execution.id
                                      AND sibling.status = 'operator_attention'
                                      AND sibling.attention_reason_code = 'preparation_attempts_exhausted'
                               )
                           ) OR (
                               -- Version 53: a SIBLING leg's nonce was taken by another transaction.
                               item.status = 'skipped' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'nonce_consumed_elsewhere' AND
                               EXISTS (
                                   SELECT 1
                                     FROM public.evm_sweep_leg_executions AS sibling
                                    WHERE sibling.fee_reservation_id =
                                              execution.fee_reservation_id
                                      AND sibling.id <> execution.id
                                      AND sibling.status = 'operator_attention'
                                      AND sibling.attention_reason_code = 'nonce_consumed_elsewhere'
                               )
                           )
                       )
                   )
               ) OR (
                   -- A parked execution keeps whichever hold state it held when
                   -- it parked: consumed if it had already settled, active if it
                   -- never got that far. Which one is not the schema's business
                   -- once a human owns the row, but it must still be one of them.
                   execution.status = 'operator_attention' AND NOT (
                       session.status = 'planned' AND (
                           (
                               item.status IN ('reserved','settled') AND
                               reservation.status IN ('active','consumed')
                           ) OR (
                               -- MIGRATION 112's exit. An execution escalated
                               -- because its preparation attempts ran out has given
                               -- its hold back and skipped its item, the same shape
                               -- the expired_unsent arm takes. Narrowed to that
                               -- exact attention code, and all three codes must
                               -- agree, so no other operator_attention case is
                               -- relaxed by this.
                               execution.attention_reason_code = 'preparation_attempts_exhausted' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'preparation_attempts_exhausted' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'preparation_attempts_exhausted'
                           ) OR (
                               -- Version 43: a gas top-up that executed and failed on chain ends its
                               -- plan the same way; the fee it paid is its own settlement row.
                               execution.kind = 'gas_top_up' AND
                               execution.attention_reason_code = 'protocol_execution_failed' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'gas_top_up_failed' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'gas_top_up_failed'
                           ) OR (
                               -- Version 53: its own nonce was taken by another transaction at a confirmed block.
                               execution.attention_reason_code = 'nonce_consumed_elsewhere' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'nonce_consumed_elsewhere' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'nonce_consumed_elsewhere'
                           ) OR (
                               -- Version 93: a reorged gas top-up the door closed; its item skipped on the proof.
                               execution.kind = 'gas_top_up' AND
                               execution.attention_reason_code = 'closed_by_operator' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'nonce_consumed_elsewhere' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'nonce_consumed_elsewhere'
                           ) OR (
                               -- Version 96: a leg parked before any byte was signed, its plan's evidence stale.
                               execution.attention_reason_code = 'plan_expired_unsigned' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'plan_expired_unsigned' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'plan_expired_unsigned'
                           )
                       )
                   )
               ) OR (
                   -- An expiration that passed with the bytes off-chain
                   -- means the fee was never spent, so the hold must go
                   -- back to the project. The item leaves the active lane
                   -- as skipped: a later session re-observes the balance
                   -- and plans afresh, which is why this is not a retry of
                   -- the same plan at a second signing generation.
                   execution.status = 'expired_unsent' AND NOT (
                       session.status = 'planned' AND
                       item.status = 'skipped' AND
                       reservation.status = 'released' AND
                       reservation.release_reason_code IN ('expired_without_inclusion','rejected_before_send')
                   )
               ) OR (
                   execution.status NOT IN (
                       'cancelled','settled','reorg_pending','operator_attention',
                       'expired_unsent'
                   ) AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status = 'active'
                   )
               ) OR (
                   -- `nonce IS NOT NULL` rather than mere existence: a
                   -- Tron allocation exists to hold the address lane and
                   -- burns no replay slot, so a leg that failed before it
                   -- ever signed is not evidence of a spendable nonce.
                   execution.status = 'failed' AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                          AND allocation.nonce IS NOT NULL
                   )
               ) OR (
                   -- A nonce-bearing execution must never lose its hold. The
                   -- accepted set is active-or-consumed rather than active alone
                   -- so a settled leg that later parked still satisfies it; the
                   -- arms above already pin the exact hold for every status that
                   -- is not parked.
                   execution.status NOT IN (
                       'settled','reorg_pending','expired_unsent'
                   ) AND
                   (session.status <> 'planned' OR
                    item.status NOT IN ('reserved','settled') OR
                    reservation.status NOT IN ('active','consumed')) AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                          AND allocation.nonce IS NOT NULL
                          -- Version 43: except the nonce a failed top-up's own transaction spent.
                          AND NOT (
                              allocation.status = 'confirmed' AND
                              execution.status = 'operator_attention' AND
                              execution.kind = 'gas_top_up' AND
                              execution.attention_reason_code = 'protocol_execution_failed'
                          )
                          -- Version 53: nor one another transaction took, proven on the allocation.
                          AND NOT (
                              allocation.status = 'replaced' AND
                              execution.status = 'operator_attention' AND
                              execution.attention_reason_code = 'nonce_consumed_elsewhere'
                          )
                          -- Version 93: nor a reorged gas top-up's confirmed one; its item skipped on the proof.
                          AND NOT (
                              allocation.status = 'confirmed' AND
                              execution.status = 'operator_attention' AND
                              execution.kind = 'gas_top_up' AND
                              execution.attention_reason_code IN ('nonce_consumed_elsewhere', 'closed_by_operator')
                          )
                   )
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep execution, parent, and fee-hold lifecycle must change atomically before signing'
            USING ERRCODE = '23514';
    END IF;

    -- A hold is consumed exactly when every leg its plan called for has charged
    -- its fee. Both directions matter: consuming early would release money the
    -- remaining leg still has to spend, and leaving it active once every leg
    -- has paid would hold the project's balance down forever.
    --
    -- The count is over fee settlements, not over legs currently in 'settled'.
    -- A settlement record is immutable evidence that money actually left; a
    -- leg's status is not, because a reorg moves a settled leg back out. Keying
    -- on the mutable one would demand that a consumed hold un-consume itself,
    -- which terminal-immutability forbids and which would be wrong anyway —
    -- the fee was really paid.
    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_items AS item
            ON item.id = reservation.evm_sweep_item_id
         WHERE item.id = checked_item_id
           AND reservation.status IN ('active','consumed')
           AND (
               reservation.status = 'consumed'
           ) IS DISTINCT FROM (
               (
                   SELECT count(*)
                     FROM public.evm_sweep_fee_settlements AS settlement
                    WHERE settlement.fee_reservation_id = reservation.id
               ) = (
                   CASE
                       WHEN reservation.native_plan_id IS NOT NULL THEN 1
                       ELSE (
                           SELECT count(*)
                             FROM public.evm_sweep_erc20_plan_legs AS leg
                            WHERE leg.erc20_plan_id = reservation.erc20_plan_id
                              AND leg.blockchain_id = reservation.blockchain_id
                       )
                   END
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee hold is consumed exactly when every planned leg has charged its fee'
            USING ERRCODE = '23514';
    END IF;
END;
$$;


ALTER FUNCTION public.assert_evm_sweep_item_execution_parent_consistency(checked_session_id uuid, checked_item_id uuid) OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.assert_evm_sweep_item_reservation_consistency(checked_session_id uuid, checked_item_id uuid) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    SET enable_seqscan TO 'off'
    AS $$
DECLARE
    session_status TEXT;
    session_cancelled_by TEXT;
    session_cancelled_at TIMESTAMPTZ;
BEGIN
    SELECT session.status, session.cancelled_by, session.cancelled_at
      INTO session_status, session_cancelled_by, session_cancelled_at
      FROM public.evm_sweep_sessions AS session
     WHERE session.id = checked_session_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM sweep reservation session is missing'
            USING ERRCODE = '23503';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_items AS item
         WHERE item.id = checked_item_id
           AND (item.status IN ('reserved','settled')) IS DISTINCT FROM EXISTS (
               SELECT 1
                 FROM public.evm_sweep_fee_reservations AS reservation
                WHERE reservation.evm_sweep_item_id = item.id
                  AND reservation.status IN ('active','consumed')
           )
    ) THEN
        RAISE EXCEPTION 'reserved EVM sweep item and active fee hold must exist together'
            USING ERRCODE = '23514';
    END IF;

    IF session_status = 'cancelled' AND (
        EXISTS (
            SELECT 1
              FROM public.evm_sweep_items AS item
             WHERE item.id = checked_item_id
               AND item.status NOT IN ('skipped','cancelled')
        ) OR EXISTS (
            SELECT 1
              FROM public.evm_sweep_fee_reservations AS reservation
              JOIN public.evm_sweep_items AS item
                ON item.id = reservation.evm_sweep_item_id
             WHERE item.id = checked_item_id
               AND reservation.status = 'active'
        )
    ) THEN
        RAISE EXCEPTION 'cancelled EVM sweep session must release holds and terminalize items atomically'
            USING ERRCODE = '23514';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_items AS item
            ON item.id = reservation.evm_sweep_item_id
         WHERE item.id = checked_item_id
           AND (
               (reservation.status = 'active' AND (
                    item.status <> 'reserved' OR session_status <> 'planned'
               )) OR
               -- A consumed hold means every planned leg charged its fee, which
               -- is the end of this item's sweep. The session stays 'planned'
               -- forever (that is its planning OUTCOME, not a lifecycle stage —
               -- see migration 61), so only the item moves.
               (reservation.status = 'consumed' AND (
                    item.status <> 'settled' OR session_status <> 'planned'
               )) OR
               (reservation.status = 'released' AND
                reservation.release_reason_code = 'session_cancelled' AND (
                    item.status <> 'cancelled' OR session_status <> 'cancelled' OR
                    reservation.released_by IS DISTINCT FROM session_cancelled_by OR
                    reservation.terminal_at > session_cancelled_at
               )) OR
               -- A hold released because the signed bytes expired unsent
               -- belongs to a session that is still planned and to an item
               -- that left the lane. It has no cancellation to agree with,
               -- so it is checked against its own evidence instead.
               (reservation.status = 'released' AND
                reservation.release_reason_code IN ('expired_without_inclusion','rejected_before_send') AND (
                    item.status <> 'skipped' OR session_status <> 'planned' OR NOT EXISTS (
                        SELECT 1
                          FROM public.evm_sweep_leg_executions AS execution
                         WHERE execution.fee_reservation_id = reservation.id
                           AND execution.status = 'expired_unsent'
                    )
               ))
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee hold lifecycle conflicts with item/session evidence'
            USING ERRCODE = '23514';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_items AS item
            ON item.id = reservation.evm_sweep_item_id
         WHERE item.id = checked_item_id
           AND NOT (
               (
                   reservation.native_plan_id IS NOT NULL AND
                   reservation.erc20_plan_id IS NULL AND
                   EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_native_plans AS plan
                         JOIN public.chain_assets AS asset
                           ON asset.id = plan.chain_asset_id
                          AND asset.blockchain_id = plan.blockchain_id
                        WHERE plan.id = reservation.native_plan_id
                          AND plan.evm_sweep_item_id = reservation.evm_sweep_item_id
                          AND plan.blockchain_id = reservation.blockchain_id
                          AND plan.chain_asset_id = reservation.native_chain_asset_id
                          AND plan.plan_generation = reservation.plan_generation
                          AND plan.outcome = 'native_transfer'
                          AND asset.standard = 'native'
                          AND asset.amount_model = 'atomic_integer'
                          AND reservation.amount *
                              power(10::numeric, asset.decimals) =
                              plan.maximum_fee_atomic
                          AND NOT EXISTS (
                              SELECT 1
                                FROM public.evm_sweep_native_plans AS newer
                               WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
                                 AND newer.plan_generation > plan.plan_generation
                          )
                   )
               ) OR (
                   reservation.native_plan_id IS NULL AND
                   reservation.erc20_plan_id IS NOT NULL AND
                   EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_erc20_plans AS plan
                         JOIN public.chain_assets AS asset
                           ON asset.id = plan.native_chain_asset_id
                          AND asset.blockchain_id = plan.blockchain_id
                        WHERE plan.id = reservation.erc20_plan_id
                          AND plan.evm_sweep_item_id = reservation.evm_sweep_item_id
                          AND plan.blockchain_id = reservation.blockchain_id
                          AND plan.native_chain_asset_id = reservation.native_chain_asset_id
                          AND plan.plan_generation = reservation.plan_generation
                          AND plan.outcome = 'token_transfer'
                          AND asset.standard = 'native'
                          AND asset.amount_model = 'atomic_integer'
                          AND reservation.amount *
                              power(10::numeric, asset.decimals) =
                              plan.aggregate_maximum_fee_atomic
                          AND NOT EXISTS (
                              SELECT 1
                                FROM public.evm_sweep_erc20_plans AS newer
                               WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
                                 AND newer.plan_generation > plan.plan_generation
                          )
                   )
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee reservation provenance conflicts with its plan'
            USING ERRCODE = '23514';
    END IF;
END;
$$;


ALTER FUNCTION public.assert_evm_sweep_item_reservation_consistency(checked_session_id uuid, checked_item_id uuid) OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.assert_evm_sweep_reservation_consistency(checked_session_id uuid) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
    session_status TEXT;
    session_cancelled_by TEXT;
    session_cancelled_at TIMESTAMPTZ;
BEGIN
    SELECT session.status, session.cancelled_by, session.cancelled_at
      INTO session_status, session_cancelled_by, session_cancelled_at
      FROM public.evm_sweep_sessions AS session
     WHERE session.id = checked_session_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM sweep reservation session is missing'
            USING ERRCODE = '23503';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_items AS item
         WHERE item.session_id = checked_session_id
           AND (item.status IN ('reserved','settled')) IS DISTINCT FROM EXISTS (
               SELECT 1
                 FROM public.evm_sweep_fee_reservations AS reservation
                WHERE reservation.evm_sweep_item_id = item.id
                  AND reservation.status IN ('active','consumed')
           )
    ) THEN
        RAISE EXCEPTION 'reserved EVM sweep item and active fee hold must exist together'
            USING ERRCODE = '23514';
    END IF;

    IF session_status = 'cancelled' AND (
        EXISTS (
            SELECT 1
              FROM public.evm_sweep_items AS item
             WHERE item.session_id = checked_session_id
               AND item.status NOT IN ('skipped','cancelled')
        ) OR EXISTS (
            SELECT 1
              FROM public.evm_sweep_fee_reservations AS reservation
              JOIN public.evm_sweep_items AS item
                ON item.id = reservation.evm_sweep_item_id
             WHERE item.session_id = checked_session_id
               AND reservation.status = 'active'
        )
    ) THEN
        RAISE EXCEPTION 'cancelled EVM sweep session must release holds and terminalize items atomically'
            USING ERRCODE = '23514';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_items AS item
            ON item.id = reservation.evm_sweep_item_id
         WHERE item.session_id = checked_session_id
           AND (
               (reservation.status = 'active' AND (
                    item.status <> 'reserved' OR session_status <> 'planned'
               )) OR
               -- A consumed hold means every planned leg charged its fee, which
               -- is the end of this item's sweep. The session stays 'planned'
               -- forever (that is its planning OUTCOME, not a lifecycle stage —
               -- see migration 61), so only the item moves.
               (reservation.status = 'consumed' AND (
                    item.status <> 'settled' OR session_status <> 'planned'
               )) OR
               (reservation.status = 'released' AND
                reservation.release_reason_code = 'session_cancelled' AND (
                    item.status <> 'cancelled' OR session_status <> 'cancelled' OR
                    reservation.released_by IS DISTINCT FROM session_cancelled_by OR
                    reservation.terminal_at > session_cancelled_at
               )) OR
               -- A hold released because the signed bytes expired unsent
               -- belongs to a session that is still planned and to an item
               -- that left the lane. It has no cancellation to agree with,
               -- so it is checked against its own evidence instead.
               (reservation.status = 'released' AND
                reservation.release_reason_code IN ('expired_without_inclusion','rejected_before_send') AND (
                    item.status <> 'skipped' OR session_status <> 'planned' OR NOT EXISTS (
                        SELECT 1
                          FROM public.evm_sweep_leg_executions AS execution
                         WHERE execution.fee_reservation_id = reservation.id
                           AND execution.status = 'expired_unsent'
                    )
               ))
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee hold lifecycle conflicts with item/session evidence'
            USING ERRCODE = '23514';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_items AS item
            ON item.id = reservation.evm_sweep_item_id
         WHERE item.session_id = checked_session_id
           AND NOT (
               (
                   reservation.native_plan_id IS NOT NULL AND
                   reservation.erc20_plan_id IS NULL AND
                   EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_native_plans AS plan
                         JOIN public.chain_assets AS asset
                           ON asset.id = plan.chain_asset_id
                          AND asset.blockchain_id = plan.blockchain_id
                        WHERE plan.id = reservation.native_plan_id
                          AND plan.evm_sweep_item_id = reservation.evm_sweep_item_id
                          AND plan.blockchain_id = reservation.blockchain_id
                          AND plan.chain_asset_id = reservation.native_chain_asset_id
                          AND plan.plan_generation = reservation.plan_generation
                          AND plan.outcome = 'native_transfer'
                          AND asset.standard = 'native'
                          AND asset.amount_model = 'atomic_integer'
                          AND reservation.amount *
                              power(10::numeric, asset.decimals) =
                              plan.maximum_fee_atomic
                          AND NOT EXISTS (
                              SELECT 1
                                FROM public.evm_sweep_native_plans AS newer
                               WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
                                 AND newer.plan_generation > plan.plan_generation
                          )
                   )
               ) OR (
                   reservation.native_plan_id IS NULL AND
                   reservation.erc20_plan_id IS NOT NULL AND
                   EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_erc20_plans AS plan
                         JOIN public.chain_assets AS asset
                           ON asset.id = plan.native_chain_asset_id
                          AND asset.blockchain_id = plan.blockchain_id
                        WHERE plan.id = reservation.erc20_plan_id
                          AND plan.evm_sweep_item_id = reservation.evm_sweep_item_id
                          AND plan.blockchain_id = reservation.blockchain_id
                          AND plan.native_chain_asset_id = reservation.native_chain_asset_id
                          AND plan.plan_generation = reservation.plan_generation
                          AND plan.outcome = 'token_transfer'
                          AND asset.standard = 'native'
                          AND asset.amount_model = 'atomic_integer'
                          AND reservation.amount *
                              power(10::numeric, asset.decimals) =
                              plan.aggregate_maximum_fee_atomic
                          AND NOT EXISTS (
                              SELECT 1
                                FROM public.evm_sweep_erc20_plans AS newer
                               WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
                                 AND newer.plan_generation > plan.plan_generation
                          )
                   )
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee reservation provenance conflicts with its plan'
            USING ERRCODE = '23514';
    END IF;
END;
$$;


ALTER FUNCTION public.assert_evm_sweep_reservation_consistency(checked_session_id uuid) OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.assert_sweep_chain_identity_pairing() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    chain_namespace TEXT;
BEGIN
    SELECT runtime.namespace INTO chain_namespace
      FROM public.chain_runtime_identities AS runtime
     WHERE runtime.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'sweep row references a network with no runtime identity'
            USING ERRCODE = '23503';
    END IF;
    IF chain_namespace = 'eip155' THEN
        IF NEW.eip155_chain_id IS NULL THEN
            RAISE EXCEPTION 'an eip155 sweep row must carry its EIP-155 chain id'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.eip155_chain_id IS NOT NULL THEN
        RAISE EXCEPTION 'a % sweep row must not carry an EIP-155 chain id', chain_namespace
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.assert_sweep_chain_identity_pairing() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.check_evm_sweep_broadcast_state_consistency() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    checked_execution_id UUID;
BEGIN
    IF TG_TABLE_NAME = 'evm_sweep_leg_executions' THEN
        checked_execution_id := NEW.id;
    ELSIF TG_TABLE_NAME IN (
        'evm_sweep_nonce_allocations',
        'evm_sweep_signed_transaction_intents',
        'evm_sweep_broadcast_attempts',
        'evm_sweep_reconciliation_cases'
    ) THEN
        checked_execution_id := NEW.evm_sweep_leg_execution_id;
    ELSE
        RAISE EXCEPTION 'unsupported EVM sweep broadcast consistency relation'
            USING ERRCODE = '55000';
    END IF;
    PERFORM public.assert_evm_sweep_broadcast_state_consistency(
        checked_execution_id
    );
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.check_evm_sweep_broadcast_state_consistency() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.check_evm_sweep_execution_parent_consistency() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    checked_session_id UUID;
    checked_item_id UUID;
BEGIN
    IF TG_TABLE_NAME = 'evm_sweep_sessions' THEN
        -- The only session column the checks read.
        IF TG_OP = 'UPDATE' AND NEW.status IS NOT DISTINCT FROM OLD.status THEN
            RETURN NULL;
        END IF;
        PERFORM public.assert_evm_sweep_execution_parent_consistency(NEW.id);
        RETURN NULL;
    ELSIF TG_TABLE_NAME = 'evm_sweep_items' THEN
        checked_session_id := NEW.session_id;
        checked_item_id := NEW.id;
    ELSIF TG_TABLE_NAME = 'evm_sweep_fee_reservations' THEN
        SELECT item.session_id, item.id
          INTO checked_session_id, checked_item_id
          FROM public.evm_sweep_items AS item
         WHERE item.id = NEW.evm_sweep_item_id;
    ELSIF TG_TABLE_NAME = 'evm_sweep_leg_executions' THEN
        checked_session_id := NEW.session_id;
        checked_item_id := NEW.evm_sweep_item_id;
    ELSE
        RAISE EXCEPTION 'unsupported EVM sweep execution consistency relation'
            USING ERRCODE = '55000';
    END IF;
    PERFORM public.assert_evm_sweep_item_execution_parent_consistency(
        checked_session_id, checked_item_id
    );
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.check_evm_sweep_execution_parent_consistency() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.check_evm_sweep_reservation_consistency() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
    checked_session_id UUID;
    checked_item_id UUID;
BEGIN
    IF TG_TABLE_NAME = 'evm_sweep_sessions' THEN
        -- The only session columns the checks read.
        IF TG_OP = 'UPDATE' AND NEW.status IS NOT DISTINCT FROM OLD.status AND
           NEW.cancelled_by IS NOT DISTINCT FROM OLD.cancelled_by AND
           NEW.cancelled_at IS NOT DISTINCT FROM OLD.cancelled_at THEN
            RETURN NULL;
        END IF;
        PERFORM public.assert_evm_sweep_reservation_consistency(NEW.id);
        RETURN NULL;
    ELSIF TG_TABLE_NAME = 'evm_sweep_items' THEN
        checked_session_id := NEW.session_id;
        checked_item_id := NEW.id;
    ELSIF TG_TABLE_NAME = 'evm_sweep_fee_reservations' THEN
        SELECT item.session_id, item.id
          INTO checked_session_id, checked_item_id
          FROM public.evm_sweep_items AS item
         WHERE item.id = NEW.evm_sweep_item_id;
    ELSIF TG_TABLE_NAME = 'evm_sweep_erc20_plan_legs' THEN
        SELECT item.session_id, item.id
          INTO checked_session_id, checked_item_id
          FROM public.evm_sweep_erc20_plans AS plan
          JOIN public.evm_sweep_items AS item
            ON item.id = plan.evm_sweep_item_id
         WHERE plan.id = NEW.erc20_plan_id;
    ELSE
        SELECT item.session_id, item.id
          INTO checked_session_id, checked_item_id
          FROM public.evm_sweep_items AS item
         WHERE item.id = NEW.evm_sweep_item_id;
    END IF;
    PERFORM public.assert_evm_sweep_item_reservation_consistency(checked_session_id, checked_item_id);
    IF TG_TABLE_NAME = 'evm_sweep_erc20_plan_legs' THEN
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_fee_reservations AS reservation
             WHERE reservation.erc20_plan_id = NEW.erc20_plan_id
        ) THEN
            RAISE EXCEPTION 'EVM sweep ERC-20 plan legs are frozen once fee reservation evidence exists'
                USING ERRCODE = '55000';
        END IF;
    END IF;
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.check_evm_sweep_reservation_consistency() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.enforce_xrpl_sweep_native_plan_reserve() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    network_namespace TEXT;
    reserve_account TEXT;
    required_drops BIGINT;
BEGIN
    SELECT runtime.namespace
      INTO network_namespace
      FROM public.chain_runtime_identities AS runtime
     WHERE runtime.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'an EVM sweep native plan requires a runtime identity for the network'
            USING ERRCODE = '23503';
    END IF;
    IF network_namespace <> 'xrpl' THEN
        RETURN NEW;
    END IF;

    -- An XRPL plan that quotes a fee must quote it in drops. Reaching here in
    -- another mode means the plan was priced by a planner that does not know
    -- this chain, and its maximum_fee is denominated in something the ledger
    -- will not charge.
    IF NEW.outcome = 'native_transfer' AND NEW.fee_mode <> 'xrpl_drops' THEN
        RAISE EXCEPTION 'an XRPL consolidation must be priced in drops, got fee mode %',
            NEW.fee_mode
            USING ERRCODE = '23514';
    END IF;

    SELECT reserve.account_address, reserve.reserve_drops
      INTO reserve_account, required_drops
      FROM public.xrpl_sweep_account_reserves AS reserve
     WHERE reserve.balance_observation_id = NEW.balance_observation_id
       AND reserve.evm_sweep_item_id = NEW.evm_sweep_item_id
       AND reserve.blockchain_id = NEW.blockchain_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION
            'an XRPL consolidation plan requires the account reserve its balance observation recorded'
            USING ERRCODE = '23503';
    END IF;
    IF reserve_account IS DISTINCT FROM NEW.source_address THEN
        RAISE EXCEPTION
            'an XRPL consolidation plan for % carries the reserve of %',
            NEW.source_address, reserve_account
            USING ERRCODE = '23514';
    END IF;
    IF NEW.retain_amount_atomic < required_drops THEN
        RAISE EXCEPTION
            'an XRPL consolidation may not move XRP below the account reserve: % owes % drops of reserve and the plan retains only %',
            NEW.source_address, required_drops, NEW.retain_amount_atomic
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.enforce_xrpl_sweep_native_plan_reserve() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.evm_nonce_consumed_elsewhere(checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.evm_nonce_consumption_proofs AS proof
                 JOIN public.chain_blocks AS block
                   ON block.id = proof.block_id
                  AND block.blockchain_id = proof.blockchain_id
                  AND block.position = proof.block_position
                  AND block.block_hash = proof.block_hash
                  AND block.status = 'canonical'
                WHERE proof.blockchain_id = checked_blockchain_id
                  AND proof.address = lower(checked_address)
                  AND proof.nonce = checked_nonce
                  AND proof.block_position <= public.evm_confirmed_position(proof.blockchain_id)
                  AND NOT EXISTS (
                      SELECT 1 FROM public.evm_nonce_proof_retirements AS retired WHERE retired.proof_id = proof.id)
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.chain_transactions AS landed
                WHERE landed.blockchain_id = checked_blockchain_id
                  AND landed.tx_hash = own_tx_hash
                  AND landed.state <> 'reverted'
           );
$$;


ALTER FUNCTION public.evm_nonce_consumed_elsewhere(checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text) OWNER TO fiatless_schema_owner;

CREATE OR REPLACE FUNCTION public.guard_evm_nonce_gap_fill() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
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
           (OLD.status <> 'requested' AND (NEW.tx_hash, NEW.signed_transaction_bytes, NEW.signed_at)
               IS DISTINCT FROM (OLD.tx_hash, OLD.signed_transaction_bytes, OLD.signed_at)) OR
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
               AND ours.nonce = NEW.nonce) OR
        EXISTS (
            SELECT 1
              FROM public.evm_sweep_nonce_allocations AS ours
              JOIN public.evm_sweep_signed_transaction_intents AS intent
                ON intent.evm_sweep_nonce_allocation_id = ours.id
             WHERE ours.blockchain_id = NEW.blockchain_id AND ours.address = NEW.address
               AND ours.nonce = NEW.nonce)) THEN
        RAISE EXCEPTION 'a nonce gap fill takes only a nonce never signed by the gateway, below a waiting payout'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.guard_evm_nonce_gap_fill() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.guard_evm_outbound_nonce_family() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    locked_nonce_state_id UUID;
BEGIN
    SELECT state.id
      INTO locked_nonce_state_id
      FROM public.evm_account_nonce_states AS state
     WHERE state.id = NEW.nonce_state_id
       AND state.blockchain_id = NEW.blockchain_id
       AND state.address = NEW.address
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM nonce state identity does not match outbound allocation'
            USING ERRCODE = '23503';
    END IF;

    IF TG_TABLE_NAME = 'evm_nonce_allocations' THEN
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_nonce_allocations AS allocation
             WHERE allocation.nonce_state_id = NEW.nonce_state_id
               AND allocation.status IN (
                   'allocated','signed','broadcast','reconciliation_required',
                   'operator_attention'
               )
        ) THEN
            RAISE EXCEPTION 'EVM nonce state already has a nonterminal sweep allocation'
                USING ERRCODE = '23505',
                      CONSTRAINT = 'uq_evm_outbound_nonce_lane_one_nonterminal';
        END IF;
    ELSIF TG_TABLE_NAME = 'evm_sweep_nonce_allocations' THEN
        IF EXISTS (
            SELECT 1
              FROM public.evm_nonce_allocations AS allocation
             WHERE allocation.nonce_state_id = NEW.nonce_state_id
               AND allocation.status IN (
                   'allocated','signed','broadcast','reconciliation_required'
               )
        ) THEN
            RAISE EXCEPTION 'EVM nonce state already has a nonterminal withdrawal allocation'
                USING ERRCODE = '23505',
                      CONSTRAINT = 'uq_evm_outbound_nonce_lane_one_nonterminal';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported EVM outbound nonce allocation family'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.guard_evm_outbound_nonce_family() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.protect_evm_sweep_broadcast_attempt() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    governing_status TEXT;
    governing_fence BIGINT;
    governing_owner TEXT;
    governing_lease_expires_at TIMESTAMPTZ;
    expected_hash TEXT;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep broadcast attempts cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.evm_sweep_leg_execution_id IS DISTINCT FROM OLD.evm_sweep_leg_execution_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.attempt_number IS DISTINCT FROM OLD.attempt_number OR
       NEW.attempt_token IS DISTINCT FROM OLD.attempt_token OR
       NEW.execution_fencing_token IS DISTINCT FROM OLD.execution_fencing_token OR
       NEW.reconciliation_case_id IS DISTINCT FROM OLD.reconciliation_case_id OR
       NEW.reconciliation_fencing_token IS DISTINCT FROM OLD.reconciliation_fencing_token OR
       NEW.provider IS DISTINCT FROM OLD.provider OR
       NEW.worker_id IS DISTINCT FROM OLD.worker_id OR
       NEW.started_at IS DISTINCT FROM OLD.started_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep broadcast attempt identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep broadcast attempt updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status <> 'started' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep broadcast attempts are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'started' AND
        NEW.status IN ('accepted','rejected','ambiguous')
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep broadcast attempt status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF OLD.reconciliation_case_id IS NULL THEN
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at
          INTO governing_status, governing_fence, governing_owner,
               governing_lease_expires_at
          FROM public.evm_sweep_leg_executions
         WHERE id = OLD.evm_sweep_leg_execution_id
           AND blockchain_id = OLD.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR governing_status <> 'signing' OR
           governing_fence IS DISTINCT FROM OLD.execution_fencing_token OR
           governing_owner IS DISTINCT FROM OLD.worker_id THEN
            RAISE EXCEPTION 'EVM sweep attempt no longer belongs to its fenced signing owner'
                USING ERRCODE = '40001';
        END IF;
    ELSE
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at
          INTO governing_status, governing_fence, governing_owner,
               governing_lease_expires_at
          FROM public.evm_sweep_reconciliation_cases
         WHERE id = OLD.reconciliation_case_id
           AND signed_transaction_intent_id = OLD.signed_transaction_intent_id
           AND evm_sweep_leg_execution_id = OLD.evm_sweep_leg_execution_id
           AND blockchain_id = OLD.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR governing_status <> 'running' OR
           governing_fence IS DISTINCT FROM OLD.reconciliation_fencing_token OR
           governing_owner IS DISTINCT FROM OLD.worker_id THEN
            RAISE EXCEPTION 'EVM sweep attempt no longer belongs to its fenced reconciliation owner'
                USING ERRCODE = '40001';
        END IF;
    END IF;

    IF NEW.status IS NOT DISTINCT FROM OLD.status THEN
        IF NEW IS DISTINCT FROM OLD THEN
            RAISE EXCEPTION 'started EVM sweep attempt changes require a terminal result'
                USING ERRCODE = '55000';
        END IF;
        RETURN NEW;
    END IF;

    IF NEW.status = 'accepted' THEN
        IF governing_lease_expires_at IS NULL OR
           governing_lease_expires_at <= clock_timestamp() OR
           OLD.safe_context IS DISTINCT FROM
               '{"exact_persisted_bytes":true,"phase":"prepared_no_send"}'::jsonb OR
           NEW.safe_context IS DISTINCT FROM
               '{"exact_persisted_bytes":true,"network_send_attempted":true,"phase":"accepted"}'::jsonb THEN
            RAISE EXCEPTION 'accepted EVM sweep attempt requires its live fenced exact-byte callback'
                USING ERRCODE = '40001';
        END IF;
        SELECT tx_hash
          INTO expected_hash
          FROM public.evm_sweep_signed_transaction_intents
         WHERE id = OLD.signed_transaction_intent_id
           AND evm_sweep_leg_execution_id = OLD.evm_sweep_leg_execution_id
           AND blockchain_id = OLD.blockchain_id;
        IF NOT FOUND OR NEW.provider_reference IS DISTINCT FROM expected_hash THEN
            RAISE EXCEPTION 'accepted EVM sweep provider reference must equal the immutable transaction hash'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.status = 'rejected' THEN
        IF NEW.safe_context IS DISTINCT FROM
               '{"exact_persisted_bytes":true,"network_send_attempted":false,"phase":"rejected"}'::jsonb THEN
            RAISE EXCEPTION 'rejected EVM sweep attempt must prove no network send was attempted'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.status = 'ambiguous' THEN
        IF NEW.safe_context IS DISTINCT FROM
               '{"exact_persisted_bytes":true,"phase":"ambiguous","send_outcome":"unknown"}'::jsonb THEN
            RAISE EXCEPTION 'ambiguous EVM sweep attempt must preserve an unknown exact-byte send outcome'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_broadcast_attempt() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.protect_evm_sweep_canonical_reorg_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_leg_execution_id IS DISTINCT FROM OLD.evm_sweep_leg_execution_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.chain_transaction_id IS DISTINCT FROM OLD.chain_transaction_id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.transaction_link_id IS DISTINCT FROM OLD.transaction_link_id OR
       NEW.fee_reservation_id IS DISTINCT FROM OLD.fee_reservation_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.tx_hash IS DISTINCT FROM OLD.tx_hash OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.former_execution_status IS DISTINCT FROM OLD.former_execution_status OR
       NEW.former_transaction_state IS DISTINCT FROM OLD.former_transaction_state OR
       NEW.former_inclusion_block_id IS DISTINCT FROM OLD.former_inclusion_block_id OR
       NEW.former_inclusion_position IS DISTINCT FROM OLD.former_inclusion_position OR
       NEW.former_inclusion_block_hash IS DISTINCT FROM OLD.former_inclusion_block_hash OR
       NEW.reason_code IS DISTINCT FROM OLD.reason_code OR
       NEW.audit_event_id IS DISTINCT FROM OLD.audit_event_id OR
       NEW.detected_by IS DISTINCT FROM OLD.detected_by OR
       NEW.detected_at IS DISTINCT FROM OLD.detected_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case evidence is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'resolved' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'resolved EVM sweep canonical reorg cases are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    -- operator_attention ends only through the audited door, which resolves the case as superseded.
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'open' AND NEW.status IN ('reappeared', 'operator_attention')) OR
        (OLD.status = 'reappeared' AND NEW.status IN ('resolved', 'operator_attention')) OR
        (OLD.status IN ('open', 'operator_attention') AND NEW.status = 'resolved' AND
         NEW.superseded_reason_code IS NOT NULL)
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep canonical reorg case transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    -- Nothing moves a reorg_pending leg once its case has ended.
    IF NEW.status = 'resolved' AND OLD.status <> 'resolved' AND EXISTS (
        SELECT 1
          FROM public.evm_sweep_leg_executions AS execution
         WHERE execution.id = NEW.evm_sweep_leg_execution_id
           AND execution.status = 'reorg_pending'
    ) THEN
        RAISE EXCEPTION 'an EVM sweep canonical reorg case ends only after its leg leaves reorg_pending'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_canonical_reorg_case() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.protect_evm_sweep_fee_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    locked_account UUID;
    settled_total NUMERIC;
    settled_count INTEGER;
    completing_count INTEGER;
    overrun_total NUMERIC;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep fee reservations cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_item_id IS DISTINCT FROM OLD.evm_sweep_item_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.native_chain_asset_id IS DISTINCT FROM OLD.native_chain_asset_id OR
       NEW.project_asset_account_id IS DISTINCT FROM OLD.project_asset_account_id OR
       NEW.native_plan_id IS DISTINCT FROM OLD.native_plan_id OR
       NEW.erc20_plan_id IS DISTINCT FROM OLD.erc20_plan_id OR
       NEW.plan_generation IS DISTINCT FROM OLD.plan_generation OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.reservation_token IS DISTINCT FROM OLD.reservation_token OR
       NEW.reserved_by IS DISTINCT FROM OLD.reserved_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep fee reservation identity and amount are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('released','consumed') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep fee reservations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS NOT DISTINCT FROM OLD.status AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'active EVM sweep fee reservations change only by release or settlement'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (
            OLD.status = 'active' AND NEW.status = 'released' AND
            NEW.release_reason_code IN (
                'session_cancelled','expired_without_inclusion',
                'preparation_attempts_exhausted','rejected_before_send',
                'gas_top_up_failed','nonce_consumed_elsewhere',
                'plan_expired_unsigned'
            ) AND
            NEW.released_by IS NOT NULL AND btrim(NEW.released_by) <> '' AND
            NEW.terminal_at IS NOT NULL
        ) OR (
            OLD.status = 'active' AND NEW.status = 'consumed' AND
            NEW.terminal_at IS NOT NULL
        )
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep fee reservation transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status = 'consumed' THEN
        SELECT COALESCE(sum(settlement.amount), 0), count(*)
          INTO settled_total, settled_count
          FROM public.evm_sweep_fee_settlements AS settlement
         WHERE settlement.fee_reservation_id = NEW.id;
        -- The completing posting must be one of this hold's own fee
        -- settlements, so a hold can never be closed against a stranger.
        SELECT count(*) INTO completing_count
          FROM public.evm_sweep_fee_settlements AS settlement
         WHERE settlement.fee_reservation_id = NEW.id
           AND settlement.project_asset_posting_id = NEW.settlement_posting_id;
        -- A hold closed without a posting was charged nothing: every leg on
        -- it settled at zero (migration 27). Otherwise the completing posting
        -- must be one of its own settlements, as before.
        -- Every overrun its settlements admitted, as the negative sum of their incidents.
        SELECT COALESCE(sum(incident.amount), 0) INTO overrun_total
          FROM public.evm_sweep_fee_settlements AS settlement
          JOIN public.project_asset_postings AS posting ON posting.id = settlement.project_asset_posting_id
          JOIN public.chain_effects AS effect ON effect.id = posting.chain_effect_id
          JOIN public.chain_events AS event
            ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
          JOIN public.treasury_incidents AS incident
            ON incident.chain_transaction_id = event.chain_transaction_id
           AND incident.blockchain_id = event.blockchain_id
         WHERE settlement.fee_reservation_id = NEW.id
           AND incident.chain_asset_id = NEW.native_chain_asset_id
           AND incident.kind = 'fee_hold_overrun';
        IF settled_count = 0 OR settled_total > NEW.amount - overrun_total OR (
               CASE WHEN NEW.settlement_posting_id IS NULL
                    THEN settled_total <> 0
                    ELSE completing_count <> 1
               END
           ) THEN
            RAISE EXCEPTION 'consumed EVM sweep fee reservation requires its own fee settlements within the reserved maximum'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT account.id
      INTO locked_account
      FROM public.project_asset_accounts AS account
     WHERE account.id = OLD.project_asset_account_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM sweep fee reservation account disappeared'
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_fee_reservation() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.protect_evm_sweep_fee_settlement() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    posting_direction TEXT;
    posting_account UUID;
    posting_asset UUID;
    posting_role TEXT;
    posting_amount NUMERIC;
    hold_account UUID;
    hold_asset UUID;
    hold_amount NUMERIC;
    hold_status TEXT;
    settled_total NUMERIC;
    execution_status TEXT;
BEGIN
    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        RAISE EXCEPTION 'EVM sweep fee settlements are immutable'
            USING ERRCODE = '55000';
    END IF;

    SELECT reservation.project_asset_account_id, reservation.native_chain_asset_id,
           reservation.amount, reservation.status
      INTO hold_account, hold_asset, hold_amount, hold_status
      FROM public.evm_sweep_fee_reservations AS reservation
     WHERE reservation.id = NEW.fee_reservation_id
       AND reservation.blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM sweep fee settlement references no fee reservation'
            USING ERRCODE = '23503';
    END IF;
    -- A hold that has already gone terminal cannot acquire another leg's fee.
    IF hold_status <> 'active' THEN
        RAISE EXCEPTION 'EVM sweep fee settlement requires an active fee reservation'
            USING ERRCODE = '23514';
    END IF;

    SELECT execution.status INTO execution_status
      FROM public.evm_sweep_leg_executions AS execution
     WHERE execution.id = NEW.evm_sweep_leg_execution_id
       AND execution.fee_reservation_id = NEW.fee_reservation_id;
    IF NOT FOUND OR execution_status NOT IN ('broadcast','settled') THEN
        RAISE EXCEPTION 'EVM sweep fee settlement requires a broadcast leg of its own hold'
            USING ERRCODE = '23514';
    END IF;

    -- A leg that cost nothing has no fee effect and so no posting to name
    -- (migration 27): the row records the zero it charged and nothing else.
    IF NEW.project_asset_posting_id IS NULL THEN
        IF NEW.amount <> 0 THEN
            RAISE EXCEPTION 'EVM sweep fee settlement without a posting must charge nothing'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        SELECT posting.direction, posting.project_asset_account_id,
               posting.chain_asset_id, posting.role, posting.amount
          INTO posting_direction, posting_account, posting_asset,
               posting_role, posting_amount
          FROM public.project_asset_postings AS posting
         WHERE posting.id = NEW.project_asset_posting_id;
        IF NOT FOUND OR
           posting_direction <> 'debit' OR
           posting_role <> 'network_fee' OR
           posting_account IS DISTINCT FROM hold_account OR
           posting_asset IS DISTINCT FROM hold_asset OR
           posting_amount IS DISTINCT FROM NEW.amount THEN
            RAISE EXCEPTION 'EVM sweep fee settlement requires the exact native-fee debit on its hold account'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    -- The aggregate ceiling. Each leg alone may be well within the hold while
    -- the pair exceeds it, and that is precisely the overspend to refuse.
    SELECT COALESCE(sum(settlement.amount), 0) INTO settled_total
      FROM public.evm_sweep_fee_settlements AS settlement
     WHERE settlement.fee_reservation_id = NEW.fee_reservation_id;
    -- Past the hold only with an incident naming this leg's share of the overrun.
    IF settled_total + NEW.amount > hold_amount AND NOT EXISTS (
        SELECT 1
          FROM public.project_asset_postings AS posting
          JOIN public.chain_effects AS effect ON effect.id = posting.chain_effect_id
          JOIN public.chain_events AS event
            ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
          JOIN public.treasury_incidents AS incident
            ON incident.chain_transaction_id = event.chain_transaction_id
           AND incident.blockchain_id = event.blockchain_id
         WHERE posting.id = NEW.project_asset_posting_id
           AND incident.chain_asset_id = hold_asset
           AND incident.kind = 'fee_hold_overrun'
           AND incident.amount = GREATEST(hold_amount - settled_total, 0) - NEW.amount
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee settlements exceed their reserved maximum'
            USING ERRCODE = '23514';
    END IF;

    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_fee_settlement() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
    has_expired_unsent_execution BOOLEAN;
    has_exhausted_preparation BOOLEAN;
    has_failed_top_up BOOLEAN;
    has_consumed_nonce BOOLEAN;
    has_consumed_fee_hold BOOLEAN;
    has_expired_plan BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep items cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.session_id IS DISTINCT FROM OLD.session_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.deposit_wallet_id IS DISTINCT FROM OLD.deposit_wallet_id OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.derivation_path IS DISTINCT FROM OLD.derivation_path OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep item identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    -- 'settled' joins the terminal set. A finished sweep is spent evidence: a
    -- later session may already have enrolled this address for this asset, so
    -- reopening the row would put two live items on one lane behind the back of
    -- uq_evm_sweep_items_active_lane.
    IF OLD.status IN ('settled','skipped','cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep items are immutable'
            USING ERRCODE = '55000';
    END IF;

    -- The proofs for the skip arms, read once and only when needed.
    has_expired_unsent_execution := FALSE;
    has_exhausted_preparation := FALSE;
    has_failed_top_up := FALSE;
    has_consumed_nonce := FALSE;
    has_expired_plan := FALSE;
    IF OLD.status = 'reserved' AND NEW.status = 'skipped' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.status = 'expired_unsent'
        ) INTO has_expired_unsent_execution;
        -- The second admitted proof, added by migration 112. An EVM execution can
        -- never expire unsent, because an EVM transaction carries no expiration to
        -- prove non-inclusion from, so before this arm existed a two-leg sweep
        -- whose token leg could never be prepared had NO exit at all: its hold
        -- stayed 'active' forever, and an active hold also keeps the address in
        -- active_evm_address_lanes, so the address became unsweepable for every
        -- asset.
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code = 'preparation_attempts_exhausted'
        ) INTO has_exhausted_preparation;
        -- Version 43: its gas top-up executed and failed on chain, so the token leg can never run.
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.kind = 'gas_top_up'
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code = 'protocol_execution_failed'
        ) INTO has_failed_top_up;
        -- Version 53: another transaction took its leg's nonce at a confirmed block, proven on the allocation.
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
              JOIN public.evm_sweep_nonce_allocations AS allocation
                ON allocation.evm_sweep_leg_execution_id = execution.id
               AND allocation.blockchain_id = execution.blockchain_id
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code = 'nonce_consumed_elsewhere'
               AND allocation.status = 'replaced'
        ) OR EXISTS (
            -- Version 93: or the nonce of a gas top-up a reorg sent back, its confirmed allocation proven taken now.
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
              JOIN public.evm_sweep_nonce_allocations AS allocation
                ON allocation.evm_sweep_leg_execution_id = execution.id
               AND allocation.blockchain_id = execution.blockchain_id
              JOIN public.evm_sweep_signed_transaction_intents AS intent
                ON intent.evm_sweep_nonce_allocation_id = allocation.id
               AND intent.evm_sweep_leg_execution_id = execution.id
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.kind = 'gas_top_up'
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code IN ('nonce_consumed_elsewhere', 'closed_by_operator')
               AND allocation.status = 'confirmed'
               AND public.evm_nonce_consumed_elsewhere(
                       allocation.blockchain_id, allocation.address, allocation.nonce, intent.tx_hash)
        ) INTO has_consumed_nonce;
        -- Version 96: a leg parked as its plan went stale, and no leg of the item ever allocated or signed.
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code = 'plan_expired_unsigned'
        ) AND NOT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
              JOIN public.evm_sweep_nonce_allocations AS allocation
                ON allocation.evm_sweep_leg_execution_id = execution.id
             WHERE execution.evm_sweep_item_id = NEW.id
        ) AND NOT EXISTS (
            SELECT 1
              FROM public.evm_sweep_signed_transaction_intents AS intent
             WHERE intent.evm_sweep_item_id = NEW.id
        ) INTO has_expired_plan;
        IF NOT has_expired_unsent_execution AND NOT has_exhausted_preparation AND
           NOT has_failed_top_up AND NOT has_consumed_nonce AND NOT has_expired_plan THEN
            RAISE EXCEPTION
                'a reserved EVM sweep item may only be skipped once its execution expired unsent, exhausted its preparation attempts, or its gas top-up failed, or another transaction took its nonce, or its plan expired before any byte was signed'
                USING ERRCODE = '55000';
        END IF;
        -- ck_evm_sweep_items_skip already demands a non-blank reason. Pinning the
        -- exact value is what stops this arm being reused for an unrelated skip:
        -- a released hold must always be traceable to the proof that justified it.
        IF has_expired_unsent_execution AND
           NEW.skip_reason_code IS DISTINCT FROM 'expired_unsent' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item requires the expired_unsent reason code'
                USING ERRCODE = '23514';
        END IF;
        -- The second arm pins its own code for the same reason. Accepting either
        -- code against either proof would let one arm launder the other's
        -- evidence, and the release_reason_code on the hold is chosen to match.
        IF NOT has_expired_unsent_execution AND has_exhausted_preparation AND
           NEW.skip_reason_code IS DISTINCT FROM 'preparation_attempts_exhausted' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item on an exhausted preparation requires the preparation_attempts_exhausted reason code'
                USING ERRCODE = '23514';
        END IF;
        IF NOT has_expired_unsent_execution AND NOT has_exhausted_preparation AND
           has_failed_top_up AND
           NEW.skip_reason_code IS DISTINCT FROM 'gas_top_up_failed' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item on a failed gas top-up requires the gas_top_up_failed reason code'
                USING ERRCODE = '23514';
        END IF;
        IF NOT has_expired_unsent_execution AND NOT has_exhausted_preparation AND
           NOT has_failed_top_up AND has_consumed_nonce AND
           NEW.skip_reason_code IS DISTINCT FROM 'nonce_consumed_elsewhere' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item on a consumed nonce requires the nonce_consumed_elsewhere reason code'
                USING ERRCODE = '23514';
        END IF;
        IF NOT has_expired_unsent_execution AND NOT has_exhausted_preparation AND
           NOT has_failed_top_up AND NOT has_consumed_nonce AND
           NEW.skip_reason_code IS DISTINCT FROM 'plan_expired_unsigned' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item on an expired unsigned plan requires the plan_expired_unsigned reason code'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    -- The proof for the settled arm. A consumed hold is the database's own
    -- statement that every leg this item's plan called for has charged its fee,
    -- so it is exactly the evidence "the sweep finished" needs. Anything weaker
    -- would let a writer free the address lane while a second leg is still in
    -- flight, and the next session would plan the same address twice.
    has_consumed_fee_hold := FALSE;
    IF OLD.status = 'reserved' AND NEW.status = 'settled' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_fee_reservations AS reservation
             WHERE reservation.evm_sweep_item_id = NEW.id
               AND reservation.blockchain_id = NEW.blockchain_id
               AND reservation.status = 'consumed'
        ) INTO has_consumed_fee_hold;
        IF NOT has_consumed_fee_hold THEN
            RAISE EXCEPTION
                'a reserved EVM sweep item may only settle once its fee hold is consumed'
                USING ERRCODE = '55000';
        END IF;
        IF NEW.skip_reason_code IS NOT NULL THEN
            RAISE EXCEPTION 'a settled EVM sweep item carries no skip reason'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('reserved','skipped','cancelled')) OR
        (OLD.status = 'reserved' AND NEW.status = 'cancelled') OR
        (OLD.status = 'reserved' AND NEW.status = 'skipped' AND
         (has_expired_unsent_execution OR has_exhausted_preparation OR
          has_failed_top_up OR has_consumed_nonce OR has_expired_plan)) OR
        (OLD.status = 'reserved' AND NEW.status = 'settled' AND
         has_consumed_fee_hold)
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep item status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.protect_evm_sweep_leg_execution() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    has_nonce_allocation BOOLEAN;
    has_signed_intent BOOLEAN;
    expired_intent_id UUID;
    expired_intent_hash TEXT;
    intent_expiration TIMESTAMPTZ;
    allocated_nonce NUMERIC;
    has_open_reorg_case BOOLEAN;
    rejected_before_send BOOLEAN := FALSE;
    xrpl_last_ledger BIGINT;
    solana_horizon BIGINT;
    observed_height BIGINT;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep leg executions cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_item_id IS DISTINCT FROM OLD.evm_sweep_item_id OR
       NEW.session_id IS DISTINCT FROM OLD.session_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.fee_reservation_id IS DISTINCT FROM OLD.fee_reservation_id OR
       NEW.native_plan_id IS DISTINCT FROM OLD.native_plan_id OR
       NEW.erc20_plan_id IS DISTINCT FROM OLD.erc20_plan_id OR
       NEW.erc20_plan_leg_id IS DISTINCT FROM OLD.erc20_plan_leg_id OR
       NEW.plan_generation IS DISTINCT FROM OLD.plan_generation OR
       NEW.leg_ordinal IS DISTINCT FROM OLD.leg_ordinal OR
       NEW.kind IS DISTINCT FROM OLD.kind OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.created_by IS DISTINCT FROM OLD.created_by OR
       NEW.max_attempts IS DISTINCT FROM OLD.max_attempts OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep leg execution identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep leg execution updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN (
           'failed','operator_attention','cancelled','expired_unsent'
       ) AND
       NEW IS DISTINCT FROM OLD AND NOT (
           -- Parked by the expiry exit on a refused proof or exit: it may still expire, under the proof below.
           OLD.status = 'operator_attention' AND
           OLD.attention_reason_code IN ('expiry_proof_refused', 'expiry_exit_refused') AND
           NEW.status = 'expired_unsent'
       ) THEN
        RAISE EXCEPTION 'terminal EVM sweep leg executions are immutable'
            USING ERRCODE = '55000';
    END IF;
    -- `settled` stays terminal in every ordinary sense: the single exception is
    -- a canonical reorg that has already opened its own durable case, so a
    -- settled leg can never be re-opened by application code alone.
    IF OLD.status = 'settled' AND NEW.status IS NOT DISTINCT FROM OLD.status AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep leg executions are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'settled' AND NEW.status = 'reorg_pending' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_canonical_reorg_cases AS reorg
             WHERE reorg.evm_sweep_leg_execution_id = OLD.id
               AND reorg.status = 'open'
        ) INTO has_open_reorg_case;
        IF NOT has_open_reorg_case THEN
            RAISE EXCEPTION 'a settled EVM sweep leg can only move to reorg_pending under an open reorg case'
                USING ERRCODE = '55000';
        END IF;
    END IF;
    IF OLD.status = 'reorg_pending' AND NEW.status = 'settled' AND NOT EXISTS (
        SELECT 1
          FROM public.evm_sweep_canonical_reorg_cases AS reorg
         WHERE reorg.evm_sweep_leg_execution_id = OLD.id
           AND reorg.status = 'reappeared'
    ) THEN
        RAISE EXCEPTION 'a reorg_pending EVM sweep leg can only re-settle once its transaction reappeared'
            USING ERRCODE = '55000';
    END IF;
    SELECT EXISTS (
        SELECT 1
          FROM public.evm_sweep_nonce_allocations AS allocation
         WHERE allocation.evm_sweep_leg_execution_id = OLD.id
           AND allocation.nonce IS NOT NULL
    ) INTO has_nonce_allocation;
    SELECT EXISTS (
        SELECT 1
          FROM public.evm_sweep_signed_transaction_intents AS intent
         WHERE intent.evm_sweep_leg_execution_id = OLD.id
    ) INTO has_signed_intent;
    IF (has_nonce_allocation OR has_signed_intent) AND
       OLD.status = 'signing' AND (
        NEW.status IN ('failed','cancelled') OR
        (
            NEW.status = 'signing' AND (
                NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
                NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
                NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token OR
                NEW.attempt_count IS DISTINCT FROM OLD.attempt_count OR
                NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at
            )
        )
    ) THEN
        RAISE EXCEPTION 'committed sweep execution cannot be reclaimed, failed, or cancelled'
            USING ERRCODE = '55000';
    END IF;
    -- ── The no-send proof ──────────────────────────────────────────────
    --
    -- expired_unsent is the only terminal a committed execution may reach, and
    -- it exists for exactly one reason: on a protocol whose signed bytes carry
    -- an expiration, the passing of that expiration without inclusion is a
    -- DEFINITIVE proof that those bytes can never be included. EVM has no such
    -- field -- a signed EVM transaction is valid forever -- so an EVM leg must
    -- never reach here, and the nonce test below is what stops it. Removing
    -- that test would let an EVM leg release its fee hold and re-plan while the
    -- original signed transaction is still minable, which is a double spend.
    IF NEW.status = 'expired_unsent' AND OLD.status <> 'expired_unsent' THEN
        -- ORDER BY generation DESC LIMIT 1, not an unordered read.
        --
        -- uq_evm_sweep_nonce_allocations_execution_generation permits ONE
        -- allocation per generation, so a leg that was reclaimed carries more
        -- than one. Without an ordering this proof would test the nonce-is-NULL
        -- and intent-exists facts against whichever row the scan happened to
        -- return -- possibly a terminalised earlier allocation -- while the live
        -- one told a different story. assert_evm_sweep_broadcast_state_consistency
        -- already orders its equivalent lookup; this did not.
        SELECT allocation.nonce, intent.id, intent.tx_hash
          INTO allocated_nonce, expired_intent_id, expired_intent_hash
          FROM public.evm_sweep_nonce_allocations AS allocation
          LEFT JOIN public.evm_sweep_signed_transaction_intents AS intent
            ON intent.evm_sweep_nonce_allocation_id = allocation.id
         WHERE allocation.evm_sweep_leg_execution_id = OLD.id
         ORDER BY allocation.generation DESC
         LIMIT 1;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'an EVM sweep execution with no allocation cannot expire unsent'
                USING ERRCODE = '23514';
        END IF;
        IF allocated_nonce IS NOT NULL THEN
            RAISE EXCEPTION 'a nonce-bearing sweep execution has no expiration and cannot expire unsent'
                USING ERRCODE = '55000';
        END IF;
        IF expired_intent_id IS NULL THEN
            RAISE EXCEPTION 'an unsigned sweep execution cannot expire unsent'
                USING ERRCODE = '23514';
        END IF;
        -- ── The second no-send proof: rejected before send (version 28) ──
        --
        -- A broadcast attempt durably rejected BEFORE its send is this
        -- system's own record that the bytes never left the process
        -- (`rejected`, network_send_attempted false). Every attempt of the
        -- intent must say so: one ambiguous or accepted attempt means the
        -- bytes may be on the wire, and only an expiration can answer that.
        -- This proof is family-neutral and available at once; the expiration
        -- proof below is only needed when the bytes may have been sent.
        SELECT EXISTS (
                   SELECT 1
                     FROM public.evm_sweep_broadcast_attempts AS attempt
                    WHERE attempt.signed_transaction_intent_id = expired_intent_id
               ) AND NOT EXISTS (
                   SELECT 1
                     FROM public.evm_sweep_broadcast_attempts AS attempt
                    WHERE attempt.signed_transaction_intent_id = expired_intent_id
                      AND NOT (
                          attempt.status = 'rejected' AND
                          (attempt.safe_context->>'network_send_attempted') = 'false'
                      )
               )
          INTO rejected_before_send;
        IF NOT rejected_before_send THEN
            -- ── The expiration proofs, one per family (version 30) ──────
            --
            -- Each family's signed bytes carry their own horizon, and each
            -- sidecar holds it. Tron: the expiration inside the bytes, against
            -- the chain's clock (version 43). XRPL: LastLedgerSequence, compared with the ledger the
            -- scanner has committed (next_position is the first ledger not
            -- yet scanned, so every ledger below it is in chain_transactions).
            -- Solana: lastValidBlockHeight, a BLOCK HEIGHT, compared with the
            -- height of the newest canonical block the scanner committed,
            -- which the Solana source records in the block's metadata; slots
            -- skip and heights do not, so a checkpoint position cannot stand
            -- in for it. An intent with no sidecar at all has no proof.
            SELECT sidecar.expiration
              INTO intent_expiration
              FROM public.tron_sweep_transaction_intents AS sidecar
             WHERE sidecar.signed_transaction_intent_id = expired_intent_id;
            IF FOUND THEN
                IF NOT public.tron_sweep_expiration_has_passed(expired_intent_id) THEN
                    RAISE EXCEPTION 'a sweep intent whose expiration the scanner has not passed cannot be terminalized unsent'
                        USING ERRCODE = '55000', CONSTRAINT = 'unsent_leg_past_its_expiry';
                END IF;
            ELSE
                SELECT sidecar.last_ledger_sequence
                  INTO xrpl_last_ledger
                  FROM public.xrpl_sweep_transaction_intents AS sidecar
                 WHERE sidecar.signed_transaction_intent_id = expired_intent_id;
                IF FOUND THEN
                    IF NOT EXISTS (
                        SELECT 1
                          FROM public.chain_sync_checkpoints AS checkpoint
                         WHERE checkpoint.blockchain_id = OLD.blockchain_id
                           AND checkpoint.stream = 'live:xrpl:canonical:v1'
                           AND checkpoint.halted_at IS NULL
                           AND checkpoint.scanner_stale IS FALSE
                           AND checkpoint.last_error IS NULL
                           -- One past the last ledger: the scanner may still rewind that one.
                           AND checkpoint.next_position > xrpl_last_ledger + 1
                    ) THEN
                        RAISE EXCEPTION 'a sweep intent whose last ledger the scanner has not passed cannot be terminalized unsent'
                            USING ERRCODE = '55000', CONSTRAINT = 'unsent_leg_past_its_expiry';
                    END IF;
                ELSE
                    SELECT sidecar.last_valid_block_height
                      INTO solana_horizon
                      FROM public.solana_sweep_transaction_intents AS sidecar
                     WHERE sidecar.signed_transaction_intent_id = expired_intent_id;
                    IF NOT FOUND THEN
                        RAISE EXCEPTION 'expiring a sweep intent unsent requires its protocol expiration record'
                            USING ERRCODE = '23503';
                    END IF;
                    SELECT (block.metadata->>'block_height')::bigint
                      INTO observed_height
                      FROM public.chain_blocks AS block
                     WHERE block.blockchain_id = OLD.blockchain_id
                       AND block.status = 'canonical'
                       AND (block.metadata->>'block_height') IS NOT NULL
                       AND EXISTS (
                           SELECT 1
                             FROM public.chain_sync_checkpoints AS checkpoint
                            WHERE checkpoint.blockchain_id = OLD.blockchain_id
                              AND checkpoint.stream = 'live:solana:canonical:v1'
                              AND checkpoint.halted_at IS NULL
                              AND checkpoint.scanner_stale IS FALSE
                              AND checkpoint.last_error IS NULL
                       )
                     ORDER BY block.position DESC
                     LIMIT 1;
                    -- 32 blocks past the expiry: the scanner may rewind the block past it (version 146).
                    IF observed_height IS NULL OR observed_height <= solana_horizon + 32 THEN
                        RAISE EXCEPTION 'a sweep intent whose blockhash horizon the scanner has not passed cannot be terminalized unsent'
                            USING ERRCODE = '55000', CONSTRAINT = 'unsent_leg_past_its_expiry';
                    END IF;
                END IF;
            END IF;
        END IF;
        -- A started attempt is a send this transaction does not own the
        -- outcome of. Terminalizing under it would race the worker that is
        -- still inside its RPC call.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = expired_intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'a sweep intent with a started broadcast attempt cannot expire unsent'
                USING ERRCODE = '40001';
        END IF;
        -- And the chain must not already hold it. Expiration proves it cannot
        -- be included FROM NOW ON; it says nothing about a block that already
        -- included it before the deadline.
        IF EXISTS (
            SELECT 1
              FROM public.chain_transactions AS chain_transaction
             WHERE chain_transaction.blockchain_id = OLD.blockchain_id
               AND chain_transaction.tx_hash = expired_intent_hash
               AND chain_transaction.state <> 'reverted'
        ) THEN
            RAISE EXCEPTION 'a sweep intent already on the chain cannot expire unsent'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND
         NEW.status IN ('signing','failed','cancelled')) OR
        (OLD.status = 'signing' AND
         NEW.status IN (
             'broadcast','reconciliation_required','failed',
             'operator_attention','cancelled','expired_unsent'
         )) OR
        (OLD.status = 'broadcast' AND
         NEW.status IN (
             'settled','reconciliation_required','operator_attention',
             'expired_unsent'
         )) OR
        (OLD.status = 'reconciliation_required' AND
         NEW.status IN ('broadcast','operator_attention','expired_unsent')) OR
        (OLD.status = 'operator_attention' AND NEW.status = 'expired_unsent') OR
        (OLD.status = 'settled' AND NEW.status = 'reorg_pending') OR
        (OLD.status = 'reorg_pending' AND
         NEW.status IN ('settled','operator_attention'))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep leg execution status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS NOT DISTINCT FROM OLD.status THEN
        IF OLD.status = 'signing' THEN
            IF NEW.lease_owner IS NOT DISTINCT FROM OLD.lease_owner AND
               NEW.lease_acquired_at IS NOT DISTINCT FROM OLD.lease_acquired_at AND
               NEW.lease_fencing_token = OLD.lease_fencing_token AND
               NEW.attempt_count = OLD.attempt_count AND
               NEW.last_attempt_at IS NOT DISTINCT FROM OLD.last_attempt_at AND
               OLD.lease_expires_at > clock_timestamp() AND
               NEW.lease_expires_at >= OLD.lease_expires_at AND
               NEW.lease_expires_at > clock_timestamp() THEN
                NULL; -- A live owner may only extend, never shorten, its lease.
            ELSIF NOT has_nonce_allocation AND NOT has_signed_intent AND
                  OLD.lease_expires_at <= clock_timestamp() AND
                  NEW.lease_fencing_token = OLD.lease_fencing_token + 1 AND
                  NEW.attempt_count = OLD.attempt_count + 1 AND
                  NEW.lease_acquired_at >= OLD.lease_expires_at AND
                  NEW.lease_expires_at > NEW.lease_acquired_at AND
                  NEW.last_attempt_at IS NOT DISTINCT FROM NEW.lease_acquired_at AND
                  NEW.updated_at >= NEW.lease_acquired_at THEN
                NULL; -- An expired, evidence-free preparation may be reclaimed.
            ELSE
                RAISE EXCEPTION 'invalid EVM sweep signing lease renewal or reclaim'
                    USING ERRCODE = '40001';
            END IF;
        ELSIF NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
              NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
              NEW.lease_expires_at IS DISTINCT FROM OLD.lease_expires_at OR
              NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token OR
              NEW.attempt_count IS DISTINCT FROM OLD.attempt_count OR
              NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'EVM sweep execution ownership can change only through a fenced claim'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'queued' AND NEW.status = 'signing' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.lease_acquired_at IS NULL OR
           NEW.lease_expires_at <= NEW.lease_acquired_at OR
           NEW.last_attempt_at IS DISTINCT FROM NEW.lease_acquired_at OR
           NEW.updated_at < NEW.lease_acquired_at THEN
            RAISE EXCEPTION 'EVM sweep preparation claim requires exact next fence and attempt'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'signing' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'EVM sweep signing completion cannot rewrite its claim fence'
                USING ERRCODE = '40001';
        END IF;
        IF NEW.status IN ('failed','cancelled') AND has_nonce_allocation THEN
            RAISE EXCEPTION 'nonce-bearing EVM sweep execution cannot be failed or cancelled'
                USING ERRCODE = '55000';
        END IF;
    ELSIF NEW.lease_fencing_token <> OLD.lease_fencing_token OR
          NEW.attempt_count <> OLD.attempt_count OR
          NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
        RAISE EXCEPTION 'EVM sweep lifecycle transition cannot rewrite its claim fence'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_leg_execution() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.protect_evm_sweep_nonce_allocation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep nonce allocations cannot be deleted or reused'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.nonce_state_id IS DISTINCT FROM OLD.nonce_state_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.evm_sweep_leg_execution_id IS DISTINCT FROM OLD.evm_sweep_leg_execution_id OR
       NEW.execution_fencing_token IS DISTINCT FROM OLD.execution_fencing_token OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.nonce IS DISTINCT FROM OLD.nonce OR
       NEW.allocation_fencing_token IS DISTINCT FROM OLD.allocation_fencing_token OR
       NEW.allocated_by IS DISTINCT FROM OLD.allocated_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep nonce allocation identity and fences are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep nonce allocation updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN (
           'confirmed','replaced','operator_attention','expired_unsent'
       ) AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep nonce allocations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.signed_at IS NOT NULL AND NEW.signed_at IS DISTINCT FROM OLD.signed_at THEN
        RAISE EXCEPTION 'EVM sweep allocation signed timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.broadcast_at IS NOT NULL AND
       NEW.broadcast_at IS DISTINCT FROM OLD.broadcast_at THEN
        RAISE EXCEPTION 'EVM sweep allocation broadcast timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.terminal_at IS NOT NULL AND
       NEW.terminal_at IS DISTINCT FROM OLD.terminal_at THEN
        RAISE EXCEPTION 'EVM sweep allocation terminal timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    -- Version 53: replaced only on proof that another transaction took the nonce and these bytes never landed.
    IF NEW.status = 'replaced' AND OLD.status IS DISTINCT FROM 'replaced' AND NOT EXISTS (
        SELECT 1
          FROM public.evm_sweep_signed_transaction_intents AS intent
         WHERE intent.evm_sweep_nonce_allocation_id = OLD.id
           AND intent.evm_sweep_leg_execution_id = OLD.evm_sweep_leg_execution_id
           AND public.evm_nonce_consumed_elsewhere(OLD.blockchain_id, OLD.address, OLD.nonce, intent.tx_hash)
    ) THEN
        RAISE EXCEPTION 'an EVM sweep nonce allocation is replaced only on proof that another transaction took its nonce'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'allocated' AND
         NEW.status IN ('signed','reconciliation_required','operator_attention')) OR
        (OLD.status = 'signed' AND
         NEW.status IN (
             'broadcast','reconciliation_required','operator_attention',
             'expired_unsent'
         )) OR
        (OLD.status = 'broadcast' AND
         NEW.status IN (
             'confirmed','replaced','reconciliation_required','operator_attention',
             'expired_unsent'
         )) OR
        (OLD.status = 'reconciliation_required' AND
         NEW.status IN (
             'signed','broadcast','confirmed','replaced','operator_attention',
             'expired_unsent'
         ))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep nonce allocation status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_nonce_allocation() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.protect_evm_sweep_reconciliation_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    db_now TIMESTAMPTZ := clock_timestamp();
    has_started_fence_attempt BOOLEAN;
    no_send_refund BOOLEAN;
    consumed_exit BOOLEAN;
    expired_exit BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep reconciliation cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.evm_sweep_leg_execution_id IS DISTINCT FROM OLD.evm_sweep_leg_execution_id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.broadcast_attempt_id IS DISTINCT FROM OLD.broadcast_attempt_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.reason_code IS DISTINCT FROM OLD.reason_code OR
       NEW.created_by IS DISTINCT FROM OLD.created_by OR
       NEW.max_attempts IS DISTINCT FROM OLD.max_attempts OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep reconciliation identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep reconciliation updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'resolved' AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep reconciliation is immutable'
            USING ERRCODE = '55000';
    END IF;
    -- Version 53: a leg whose nonce another transaction took closes every open case beside it, evidence kept.
    consumed_exit := NEW.status = 'resolved' AND
        NEW.resolution_code IS NOT DISTINCT FROM 'nonce_consumed_elsewhere' AND
        OLD.status IN ('pending','retry','operator_attention') AND
        NEW.attention_reason_code IS NOT DISTINCT FROM OLD.attention_reason_code AND
        NEW.attention_requested_at IS NOT DISTINCT FROM OLD.attention_requested_at AND
        NEW.lease_fencing_token = OLD.lease_fencing_token AND
        NEW.attempt_count = OLD.attempt_count AND
        NEW.last_attempt_at IS NOT DISTINCT FROM OLD.last_attempt_at AND
        NEW.last_safe_error_code IS NOT DISTINCT FROM OLD.last_safe_error_code AND
        NEW.last_error_at IS NOT DISTINCT FROM OLD.last_error_at AND
        NEW.safe_context = OLD.safe_context AND
        EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
              JOIN public.evm_sweep_nonce_allocations AS allocation
                ON allocation.evm_sweep_leg_execution_id = execution.id
               AND allocation.blockchain_id = execution.blockchain_id
             WHERE execution.id = OLD.evm_sweep_leg_execution_id
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code = 'nonce_consumed_elsewhere'
               AND allocation.status = 'replaced'
        );
    -- Version 103: a leg that expired unsent closes its open cases the same way; its bytes can never land.
    expired_exit := NEW.status = 'resolved' AND
        NEW.resolution_code IS NOT DISTINCT FROM 'expired_unsent' AND
        OLD.status IN ('pending','retry','operator_attention') AND
        NEW.attention_reason_code IS NOT DISTINCT FROM OLD.attention_reason_code AND
        NEW.attention_requested_at IS NOT DISTINCT FROM OLD.attention_requested_at AND
        NEW.lease_fencing_token = OLD.lease_fencing_token AND
        NEW.attempt_count = OLD.attempt_count AND
        NEW.last_attempt_at IS NOT DISTINCT FROM OLD.last_attempt_at AND
        NEW.last_safe_error_code IS NOT DISTINCT FROM OLD.last_safe_error_code AND
        NEW.last_error_at IS NOT DISTINCT FROM OLD.last_error_at AND
        NEW.safe_context = OLD.safe_context AND
        EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
             WHERE execution.id = OLD.evm_sweep_leg_execution_id
               AND execution.status = 'expired_unsent'
        );
    -- The one way out of operator_attention: the chain holds the exact signed hash, not reverted.
    IF OLD.status = 'operator_attention' AND NEW IS DISTINCT FROM OLD AND NOT consumed_exit AND NOT expired_exit AND (
        NEW.status = 'resolved' AND
        NEW.resolution_code = 'observed_exact_transaction' AND
        NEW.attention_reason_code IS NOT DISTINCT FROM OLD.attention_reason_code AND
        NEW.attention_requested_at IS NOT DISTINCT FROM OLD.attention_requested_at AND
        NEW.lease_fencing_token = OLD.lease_fencing_token AND
        NEW.attempt_count = OLD.attempt_count AND
        NEW.last_attempt_at IS NOT DISTINCT FROM OLD.last_attempt_at AND
        NEW.last_safe_error_code IS NOT DISTINCT FROM OLD.last_safe_error_code AND
        NEW.last_error_at IS NOT DISTINCT FROM OLD.last_error_at AND
        NEW.safe_context = OLD.safe_context AND
        EXISTS (
            SELECT 1
              FROM public.evm_sweep_signed_transaction_intents AS intent
              JOIN public.chain_transactions AS landed
                ON landed.blockchain_id = intent.blockchain_id
               AND landed.tx_hash = intent.tx_hash
             WHERE intent.id = OLD.signed_transaction_intent_id
               AND intent.evm_sweep_leg_execution_id = OLD.evm_sweep_leg_execution_id
               AND intent.blockchain_id = OLD.blockchain_id
               AND landed.state <> 'reverted'
        )
    ) IS NOT TRUE THEN
        RAISE EXCEPTION 'an escalated EVM sweep reconciliation may only adopt its exact landed transaction'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status IN ('pending','retry') AND NEW.status = 'running') OR
        (OLD.status IN ('pending','retry') AND
         NEW.status = 'operator_attention') OR
        (OLD.status = 'running' AND
         NEW.status IN ('retry','operator_attention','resolved')) OR
        (OLD.status = 'operator_attention' AND NEW.status = 'resolved') OR
        (OLD.status IN ('pending','retry') AND NEW.status = 'resolved' AND (consumed_exit OR expired_exit))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep reconciliation status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF OLD.status = 'running' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.reconciliation_case_id = OLD.id
               AND attempt.reconciliation_fencing_token =
                   OLD.lease_fencing_token
               AND attempt.status = 'started'
        ) INTO has_started_fence_attempt;
    END IF;

    -- Version 56: a fee cap below the head's base fee, or a node that could not answer, sent nothing, so no attempt
    -- carries the claim's fence; a pre-send nonce read that failed left its own attempt rejected unsent. Either way
    -- the claim is refunded.
    no_send_refund := OLD.status = 'running' AND NEW.status = 'retry' AND
        NEW.attempt_count = OLD.attempt_count - 1 AND (
            (COALESCE(NEW.last_safe_error_code, '') IN (
                 'reconciliation_max_fee_below_base_fee', 'reconciliation_lookup_failed') AND NOT EXISTS (
                SELECT 1
                  FROM public.evm_sweep_broadcast_attempts AS attempt
                 WHERE attempt.reconciliation_case_id = OLD.id
                   AND attempt.reconciliation_fencing_token = OLD.lease_fencing_token
            )) OR
            (NEW.last_safe_error_code IS NOT DISTINCT FROM 'reconciliation_pre_send_failed' AND NOT EXISTS (
                SELECT 1
                  FROM public.evm_sweep_broadcast_attempts AS attempt
                 WHERE attempt.reconciliation_case_id = OLD.id
                   AND attempt.reconciliation_fencing_token = OLD.lease_fencing_token
                   AND (attempt.status <> 'rejected' OR
                        attempt.safe_error_code IS DISTINCT FROM 'reconciliation_pre_send_failed')
            ) AND EXISTS (
                SELECT 1
                  FROM public.evm_sweep_broadcast_attempts AS attempt
                 WHERE attempt.reconciliation_case_id = OLD.id
                   AND attempt.reconciliation_fencing_token = OLD.lease_fencing_token
            ))
        );

    IF NEW.status IS NOT DISTINCT FROM OLD.status THEN
        IF OLD.status = 'running' THEN
            IF NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
               NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
               NEW.lease_fencing_token <> OLD.lease_fencing_token OR
               NEW.attempt_count <> OLD.attempt_count OR
               NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at OR
               OLD.lease_expires_at <= db_now OR
               NEW.lease_expires_at < OLD.lease_expires_at OR
               NEW.lease_expires_at <= db_now THEN
                RAISE EXCEPTION 'invalid EVM sweep reconciliation heartbeat'
                    USING ERRCODE = '40001';
            END IF;
        ELSIF NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
              NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
              NEW.lease_expires_at IS DISTINCT FROM OLD.lease_expires_at OR
              NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token OR
              NEW.attempt_count IS DISTINCT FROM OLD.attempt_count OR
              NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at OR
              NEW.resolution_code IS DISTINCT FROM OLD.resolution_code OR
              NEW.resolution_actor_id IS DISTINCT FROM OLD.resolution_actor_id OR
              NEW.resolved_at IS DISTINCT FROM OLD.resolved_at THEN
            RAISE EXCEPTION 'EVM sweep reconciliation ownership and result can change only through a fenced transition'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status IN ('pending','retry') AND NEW.status = 'running' THEN
        IF OLD.next_attempt_at IS NULL OR OLD.next_attempt_at > db_now OR
           OLD.attempt_count >= OLD.max_attempts OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.lease_acquired_at IS NULL OR
           NEW.lease_expires_at <= NEW.lease_acquired_at OR
           NEW.last_attempt_at IS DISTINCT FROM NEW.lease_acquired_at OR
           NEW.next_attempt_at IS NOT NULL OR
           NEW.updated_at < NEW.lease_acquired_at THEN
            RAISE EXCEPTION 'EVM sweep reconciliation claim requires due work and exact next fence'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'running' AND NEW.status = 'retry' THEN
        IF has_started_fence_attempt OR
           (OLD.attempt_count >= OLD.max_attempts AND NOT no_send_refund) OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           (NEW.attempt_count <> OLD.attempt_count AND NOT no_send_refund) OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at OR
           NEW.next_attempt_at IS NULL OR NEW.next_attempt_at < db_now OR
           NEW.last_safe_error_code IS NULL OR
           NEW.last_error_at IS NULL THEN
            RAISE EXCEPTION 'EVM sweep reconciliation retry requires terminalized send evidence and a classified schedule'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status IN ('pending','retry') AND
          NEW.status = 'operator_attention' THEN
        IF OLD.attempt_count < OLD.max_attempts OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'only exhausted EVM sweep reconciliation may escalate without a new claim'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'running' AND
          NEW.status IN ('operator_attention','resolved') THEN
        IF has_started_fence_attempt OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'EVM sweep reconciliation completion requires its exact fenced attempt to be terminal'
                USING ERRCODE = '40001';
        END IF;
        IF NEW.status = 'resolved' AND
           NEW.resolution_actor_id IS DISTINCT FROM OLD.lease_owner THEN
            RAISE EXCEPTION 'resolved EVM sweep reconciliation must record its fenced worker'
                USING ERRCODE = '40001';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_reconciliation_case() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.protect_evm_sweep_session_pre_sign_lifecycle() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep sessions cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('failed','cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep sessions are immutable'
            USING ERRCODE = '55000';
    END IF;
    -- A completed session is spent evidence. A newer session for the same asset
    -- may already exist, so reopening this one would put two live sessions on one
    -- asset behind the back of the partial unique index.
    IF OLD.completed_at IS NOT NULL AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'completed EVM sweep sessions are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.completed_at IS NOT NULL AND OLD.completed_at IS NULL THEN
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_items AS item
             WHERE item.session_id = NEW.id AND item.status = 'queued'
        ) THEN
            RAISE EXCEPTION
                'an EVM sweep session with queued items may not be completed'
                USING ERRCODE = '23514';
        END IF;
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_fee_reservations AS reservation
              JOIN public.evm_sweep_items AS item
                ON item.id = reservation.evm_sweep_item_id
             WHERE item.session_id = NEW.id AND reservation.status = 'active'
        ) THEN
            RAISE EXCEPTION
                'an EVM sweep session with an active fee hold may not be completed'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NEW.status = 'cancelled' AND
       OLD.status NOT IN ('queued','planning','planned') THEN
        RAISE EXCEPTION 'invalid EVM sweep session cancellation transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_session_pre_sign_lifecycle() OWNER TO fiatless_schema_owner;

CREATE OR REPLACE FUNCTION public.protect_outbound_canonical_reorg_case() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    expected_compensations BIGINT;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'outbound canonical reorg cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.chain_transaction_id IS DISTINCT FROM OLD.chain_transaction_id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.evm_nonce_allocation_id IS DISTINCT FROM OLD.evm_nonce_allocation_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.tx_hash IS DISTINCT FROM OLD.tx_hash OR
       NEW.former_withdrawal_status IS DISTINCT FROM OLD.former_withdrawal_status OR
       NEW.former_transaction_state IS DISTINCT FROM OLD.former_transaction_state OR
       NEW.former_inclusion_block_id IS DISTINCT FROM OLD.former_inclusion_block_id OR
       NEW.former_inclusion_position IS DISTINCT FROM OLD.former_inclusion_position OR
       NEW.former_inclusion_block_hash IS DISTINCT FROM OLD.former_inclusion_block_hash OR
       NEW.reason_code IS DISTINCT FROM OLD.reason_code OR
       NEW.audit_event_id IS DISTINCT FROM OLD.audit_event_id OR
       NEW.detected_at IS DISTINCT FROM OLD.detected_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbound canonical reorg identity and evidence are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'resolved' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'resolved outbound canonical reorg cases are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS NOT DISTINCT FROM OLD.status AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'canonical reorg case updates require a lifecycle transition'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'open' AND NEW.status IN ('reappeared', 'operator_attention')) OR
        (OLD.status = 'reappeared' AND NEW.status IN ('operator_attention', 'resolved')) OR
        (OLD.status IN ('open', 'operator_attention') AND NEW.status = 'resolved' AND
         NEW.superseded_reason_code IS NOT NULL)
    ) THEN
        RAISE EXCEPTION 'invalid outbound canonical reorg status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'open' AND NEW.status = 'reappeared' AND NOT EXISTS (
        SELECT 1
          FROM chain_transactions transaction
          JOIN chain_blocks block
            ON block.id = transaction.inclusion_block_id
           AND block.blockchain_id = transaction.blockchain_id
           AND block.block_hash = transaction.inclusion_block_hash
         WHERE transaction.id = NEW.chain_transaction_id
           AND transaction.blockchain_id = NEW.blockchain_id
           AND transaction.tx_hash = NEW.tx_hash
           AND transaction.state = 'confirmed'
           AND transaction.succeeded IS NOT NULL
           AND block.status = 'canonical'
           AND EXISTS (
               SELECT 1
                 FROM chain_events event
                WHERE event.chain_transaction_id = transaction.id
                  AND event.blockchain_id = transaction.blockchain_id
                  AND event.block_id = block.id
                  AND event.block_hash = block.block_hash
                  AND event.status = 'canonical'
           )
    ) THEN
        RAISE EXCEPTION 'canonical reappearance requires the exact confirmed transaction and canonical inclusion'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'reappeared' AND NEW.status = 'resolved' THEN
        -- Counted, not assumed. Two is what a native transfer settles; an SPL
        -- payment that opened a token account settles three, and a failed one
        -- settles only its fee. The roots are immutable and there is one set per
        -- withdrawal, so this is the exact number of debits to undo and redo.
        SELECT count(*) INTO expected_compensations
          FROM project_asset_postings root
         WHERE root.withdrawal_id = NEW.withdrawal_id
           AND root.source_type = 'withdrawal_settlement'
           AND (NEW.former_withdrawal_status <> 'failed' OR root.role = 'network_fee');
        IF (
            (
                SELECT count(*)
                  FROM outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'orphan_reversal'
            ) <> expected_compensations OR
            (
                SELECT count(*)
                  FROM outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'reappearance_redebit'
            ) <> expected_compensations OR
            EXISTS (
                SELECT 1
                  FROM outbound_canonical_reorg_posting_links orphan_link
                 WHERE orphan_link.case_id = NEW.id
                   AND orphan_link.role = 'orphan_reversal'
                   AND NOT EXISTS (
                       SELECT 1
                         FROM outbound_canonical_reorg_posting_links redebit_link
                         JOIN project_asset_postings redebit
                           ON redebit.id = redebit_link.posting_id
                        WHERE redebit_link.case_id = NEW.id
                          AND redebit_link.role = 'reappearance_redebit'
                          AND redebit.reverses_posting_id = orphan_link.posting_id
                   )
            )
        ) THEN
            RAISE EXCEPTION 'canonical reorg resolution requires complete append-only compensation evidence'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.former_withdrawal_status IN ('confirmed', 'failed') AND NOT EXISTS (
            SELECT 1
              FROM withdrawals withdrawal
              JOIN chain_transactions transaction
                ON transaction.id = NEW.chain_transaction_id
               AND transaction.blockchain_id = NEW.blockchain_id
             WHERE withdrawal.id = NEW.withdrawal_id
               AND withdrawal.status = CASE WHEN public.withdrawal_transaction_outcome(NEW.withdrawal_id, transaction.id)
                                            THEN 'confirmed' ELSE 'failed' END
        ) THEN
            RAISE EXCEPTION 'a settled payout''s reorg case resolves only once the payout carries its transaction''s outcome'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    -- Superseded. A settled payout's reversal credits would turn spendable while its bytes can still land.
    IF OLD.status IN ('open', 'operator_attention') AND NEW.status = 'resolved' THEN
        IF NEW.former_withdrawal_status IN ('confirmed', 'failed') AND EXISTS (
            SELECT 1
              FROM chain_transactions transaction
             WHERE transaction.id = NEW.chain_transaction_id
               AND transaction.blockchain_id = NEW.blockchain_id
               AND transaction.state <> 'reverted'
               AND public.withdrawal_transaction_outcome(NEW.withdrawal_id, transaction.id)
                   <> (NEW.former_withdrawal_status = 'confirmed')
        ) THEN
            -- Its bytes landed the other way and can land no more: the payout keeps what it settled.
            IF EXISTS (
                SELECT 1
                  FROM outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'orphan_reversal'
                   AND NOT EXISTS (
                       SELECT 1
                         FROM project_asset_postings redebit
                        WHERE redebit.reverses_posting_id = link.posting_id
                   )
            ) THEN
                RAISE EXCEPTION 'a settled payout''s case ends by hand only once its reversed settlement is re-debited'
                    USING ERRCODE = '23514';
            END IF;
        ELSE
            -- A settled Tron payout's case also ends once its bytes can land no more and it is failed: its
            -- reversals stand.
            IF NEW.former_withdrawal_status NOT IN ('broadcast', 'confirming') AND NOT (
                public.tron_signed_send_is_provably_absent(NEW.withdrawal_id, NEW.blockchain_id) AND EXISTS (
                    SELECT 1 FROM withdrawals AS withdrawal
                     WHERE withdrawal.id = NEW.withdrawal_id AND withdrawal.status = 'failed')) THEN
                RAISE EXCEPTION 'a settled payout''s reorg case ends only when its transaction confirms again'
                    USING ERRCODE = '23514';
            END IF;
            IF NOT EXISTS (
                SELECT 1
                  FROM chain_transactions transaction
                 WHERE transaction.id = NEW.chain_transaction_id
                   AND transaction.blockchain_id = NEW.blockchain_id
                   AND transaction.state = 'reverted'
            ) THEN
                RAISE EXCEPTION 'a reorg case whose transaction is back on chain ends by its reappearance'
                    USING ERRCODE = '23514';
            END IF;
            -- While the nonce is free the exact bytes can still land; EVM settlement would trip over them.
            IF NEW.evm_nonce_allocation_id IS NOT NULL AND NOT EXISTS (
                SELECT 1
                  FROM evm_nonce_allocations allocation
                 WHERE allocation.id = NEW.evm_nonce_allocation_id
                   AND allocation.status = 'replaced'
            ) THEN
                RAISE EXCEPTION 'an EVM reorg case is superseded only once its nonce is proven taken'
                    USING ERRCODE = '23514';
            END IF;
        END IF;
    END IF;
    IF OLD.reappeared_at IS NOT NULL AND NEW.reappeared_at IS DISTINCT FROM OLD.reappeared_at THEN
        RAISE EXCEPTION 'canonical reappearance evidence is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.operator_attention_at IS NOT NULL AND
       NEW.operator_attention_at IS DISTINCT FROM OLD.operator_attention_at THEN
        RAISE EXCEPTION 'canonical reorg operator-attention evidence is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'canonical reorg update time cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_outbound_canonical_reorg_case() OWNER TO fiatless_schema_owner;

CREATE OR REPLACE FUNCTION public.protect_withdrawal_identity_and_lifecycle() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    unchanged public.withdrawals;
    outcome_changed BOOLEAN := FALSE;
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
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
                   AND reorg.status IN ('open', 'operator_attention')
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
$$;


ALTER FUNCTION public.protect_withdrawal_identity_and_lifecycle() OWNER TO fiatless_schema_owner;

CREATE OR REPLACE FUNCTION public.queue_landings_of_inserted_transactions() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
DECLARE
    ours uuid[];
BEGIN
    SELECT array_agg(landed.id ORDER BY landed.id) INTO ours
      FROM inserted AS landed
     WHERE EXISTS (SELECT 1
                     FROM (SELECT intent.blockchain_id FROM public.signed_transaction_intents AS intent
                            WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id)
        OR EXISTS (SELECT 1
                     FROM (SELECT intent.blockchain_id FROM public.evm_sweep_signed_transaction_intents AS intent
                            WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id)
        OR EXISTS (SELECT 1 FROM public.bitcoin_sweep_intents AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id AND intent.txid = landed.tx_hash);
    IF ours IS NOT NULL THEN
        PERFORM public.refresh_landings(ours);
    END IF;
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.queue_landings_of_inserted_transactions() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.queue_landings_of_sweep_intents() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
DECLARE
    landings uuid[];
BEGIN
    SELECT array_agg(landed.id ORDER BY landed.id) INTO landings
      FROM inserted AS intent
     CROSS JOIN LATERAL (
           SELECT landed.id, landed.blockchain_id FROM public.chain_transactions AS landed
            WHERE landed.tx_hash = intent.tx_hash
           OFFSET 0) AS landed
     WHERE landed.blockchain_id = intent.blockchain_id;
    IF landings IS NOT NULL THEN
        PERFORM public.refresh_landings(landings);
    END IF;
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.queue_landings_of_sweep_intents() OWNER TO fiatless_schema_owner;

CREATE OR REPLACE FUNCTION public.refresh_landings(transaction_ids uuid[]) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    DELETE FROM public.unsettled_payout_landings AS waiting WHERE waiting.chain_transaction_id = ANY (transaction_ids);
    INSERT INTO public.unsettled_payout_landings (signed_transaction_intent_id, withdrawal_id, blockchain_id,
                                                  chain_transaction_id)
    SELECT intent.id, intent.withdrawal_id, landed.blockchain_id, landed.id
      FROM (SELECT DISTINCT touched.id FROM unnest(transaction_ids) AS touched (id)) AS touched
     CROSS JOIN LATERAL (
           SELECT landed.id, landed.blockchain_id, landed.tx_hash
             FROM public.chain_transactions AS landed WHERE landed.id = touched.id
           OFFSET 0) AS landed
     -- By hash alone (migration 142's index), then the network: on statistics of a young table a probe by both keys
     -- was priced through the (network, signed bytes) index and read the network's every intent.
     CROSS JOIN LATERAL (
           SELECT intent.id, intent.withdrawal_id, intent.blockchain_id
             FROM public.signed_transaction_intents AS intent
            WHERE intent.tx_hash = landed.tx_hash
           OFFSET 0) AS intent
     CROSS JOIN LATERAL (
           SELECT signed.kind FROM public.withdrawals AS signed WHERE signed.id = intent.withdrawal_id
           OFFSET 0) AS signed
     WHERE intent.blockchain_id = landed.blockchain_id AND signed.kind = 'payout' AND NOT EXISTS (
           SELECT 1 FROM public.project_asset_postings AS settled
            WHERE settled.withdrawal_id = intent.withdrawal_id AND settled.source_type = 'withdrawal_settlement')
     ORDER BY 1
    ON CONFLICT (signed_transaction_intent_id) DO NOTHING;
    DELETE FROM public.unlinked_sweep_landings AS waiting WHERE waiting.chain_transaction_id = ANY (transaction_ids);
    INSERT INTO public.unlinked_sweep_landings (chain_transaction_id, blockchain_id)
    SELECT landed.id, landed.blockchain_id
      FROM (SELECT DISTINCT touched.id FROM unnest(transaction_ids) AS touched (id)) AS touched
     CROSS JOIN LATERAL (
           SELECT landed.id, landed.blockchain_id, landed.tx_hash
             FROM public.chain_transactions AS landed WHERE landed.id = touched.id
           OFFSET 0) AS landed
     WHERE EXISTS (SELECT 1
                     FROM (SELECT intent.blockchain_id FROM public.evm_sweep_signed_transaction_intents AS intent
                            WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id)
           AND NOT EXISTS (SELECT 1 FROM public.evm_sweep_transaction_links AS link
                            WHERE link.chain_transaction_id = landed.id)
        OR EXISTS (SELECT 1 FROM public.bitcoin_sweep_intents AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id AND intent.txid = landed.tx_hash)
           AND NOT EXISTS (SELECT 1 FROM public.bitcoin_sweep_transaction_links AS link
                            WHERE link.chain_transaction_id = landed.id)
        OR EXISTS (SELECT 1
                     FROM (SELECT intent.withdrawal_id, intent.blockchain_id FROM public.signed_transaction_intents AS intent
                            WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
                    CROSS JOIN LATERAL (
                          SELECT moved.kind FROM public.withdrawals AS moved WHERE moved.id = intent.withdrawal_id
                          OFFSET 0) AS moved
                    WHERE intent.blockchain_id = landed.blockchain_id AND moved.kind <> 'payout')
           AND NOT EXISTS (SELECT 1 FROM public.project_chain_transaction_roles AS visible
                            WHERE visible.chain_transaction_id = landed.id AND visible.role = 'sweep')
     ORDER BY 1
    ON CONFLICT (chain_transaction_id) DO NOTHING;
END;
$$;


ALTER FUNCTION public.refresh_landings(transaction_ids uuid[]) OWNER TO fiatless_schema_owner;

CREATE OR REPLACE FUNCTION public.refresh_unswept_deposit_credits(effect_ids uuid[]) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    DELETE FROM public.unswept_deposit_credits AS credit WHERE credit.chain_effect_id = ANY (effect_ids);
    INSERT INTO public.unswept_deposit_credits (
        chain_effect_id, chain_asset_id, deposit_wallet_id, confirmed_at, credited_at)
    SELECT credit.id, credit.chain_asset_id, deposit.id, chain_tx.confirmed_at, credit.created_at
      FROM unnest(effect_ids) AS owed(id)
     CROSS JOIN LATERAL (
           SELECT credit.id, credit.blockchain_id, credit.chain_asset_id, credit.wallet_id, credit.event_id,
                  credit.created_at
             FROM public.chain_effects AS credit
            WHERE credit.id = owed.id AND credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta'
              AND credit.amount > 0
           OFFSET 0) AS credit
     CROSS JOIN LATERAL (
           SELECT deposit.id FROM public.deposit_wallets AS deposit WHERE deposit.wallet_id = credit.wallet_id
           OFFSET 0) AS deposit
     -- Each by its key alone (OFFSET 0): stale statistics otherwise read every confirmed transaction of the network,
     -- or every event of it, once per credit.
     CROSS JOIN LATERAL (
           SELECT event.blockchain_id, event.chain_transaction_id, event.status, event.finality
             FROM public.chain_events AS event WHERE event.id = credit.event_id
           OFFSET 0) AS event
     CROSS JOIN LATERAL (
           SELECT chain_tx.blockchain_id, chain_tx.state, chain_tx.confirmed_at
             FROM public.chain_transactions AS chain_tx WHERE chain_tx.id = event.chain_transaction_id
           OFFSET 0) AS chain_tx
     WHERE event.blockchain_id = credit.blockchain_id
       AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
       AND chain_tx.blockchain_id = event.blockchain_id AND chain_tx.state = 'confirmed'
       AND EXISTS (SELECT 1 FROM public.chain_sweep_policies AS policy WHERE policy.chain_asset_id = credit.chain_asset_id)
       -- The wallet's items by index alone: as an anti-join, a plan sized for thousands of credits read every item
       -- of every wallet once per credit and asked each whether it is a verdict.
       AND NOT EXISTS (
           SELECT 1
             FROM (SELECT item.id, item.created_at FROM public.evm_sweep_items AS item
                    WHERE item.deposit_wallet_id = deposit.id AND item.chain_asset_id = credit.chain_asset_id
                   OFFSET 0) AS item
            WHERE item.created_at > chain_tx.confirmed_at AND public.sweep_item_handles_credits(item.id))
       -- The wallet's sweeps after the credit by their index alone, as its items are read.
       AND NOT EXISTS (
           SELECT 1
             FROM (SELECT sweep.status FROM public.withdrawals AS sweep
                    WHERE sweep.source_wallet_id = deposit.id AND sweep.chain_asset_id = credit.chain_asset_id
                      AND sweep.kind = 'sweep' AND sweep.created_at > chain_tx.confirmed_at
                   OFFSET 0) AS sweep
            WHERE sweep.status = 'confirmed')
       AND NOT EXISTS (
           SELECT 1 FROM public.sweep_verdicts AS verdict
            WHERE verdict.deposit_wallet_id = deposit.id AND verdict.chain_asset_id = credit.chain_asset_id
              AND verdict.verdict IN ('zero_balance', 'below_threshold') AND verdict.decided_at > chain_tx.confirmed_at)
    ON CONFLICT (chain_effect_id) DO NOTHING;
END;
$$;


ALTER FUNCTION public.refresh_unswept_deposit_credits(effect_ids uuid[]) OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.reject_xrpl_sweep_account_reserve_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    -- Immutable, unlike migration 93's per-account table, which deliberately
    -- moves forward. That one is a current-state cache the withdrawal lane
    -- refuses against; this one is EVIDENCE a plan was built from, and a plan is
    -- immutable. Letting it move would let a replay recompute a retain the
    -- committed plan does not carry.
    RAISE EXCEPTION 'XRPL sweep reserve observations are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_xrpl_sweep_account_reserve_mutation() OWNER TO fiatless_schema_owner;

CREATE OR REPLACE FUNCTION public.reorg_case_fences_account(checked_account_id uuid) RETURNS boolean
    LANGUAGE sql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
        SELECT 1
          FROM public.outbound_canonical_reorg_account_fences AS fence
          JOIN public.outbound_canonical_reorg_cases AS owner ON owner.id = fence.case_id
         WHERE fence.project_asset_account_id = checked_account_id
           AND owner.status <> 'resolved'
    ) OR EXISTS (
        SELECT 1
          FROM public.evm_sweep_canonical_reorg_account_fences AS fence
          JOIN public.evm_sweep_canonical_reorg_cases AS owner ON owner.id = fence.case_id
         WHERE fence.project_asset_account_id = checked_account_id
           AND owner.status <> 'resolved'
    )
$$;


ALTER FUNCTION public.reorg_case_fences_account(checked_account_id uuid) OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.settle_credits_of_changed_sweep_item() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
DECLARE
    handled boolean := public.sweep_item_handles_credits(NEW.id);
BEGIN
    IF TG_OP = 'UPDATE' AND (
           (OLD.deposit_wallet_id, OLD.chain_asset_id, OLD.created_at)
           IS DISTINCT FROM (NEW.deposit_wallet_id, NEW.chain_asset_id, NEW.created_at)
           OR NOT handled AND (OLD.status = 'settled' OR OLD.skip_reason_code IN ('zero_balance', 'below_threshold'))) THEN
        PERFORM public.refresh_unswept_deposit_pair(OLD.deposit_wallet_id, OLD.chain_asset_id);
        PERFORM public.refresh_unswept_deposit_pair(NEW.deposit_wallet_id, NEW.chain_asset_id);
    ELSIF handled THEN
        DELETE FROM public.unswept_deposit_credits AS credit
         WHERE credit.deposit_wallet_id = NEW.deposit_wallet_id AND credit.chain_asset_id = NEW.chain_asset_id
           AND credit.confirmed_at < NEW.created_at;
    END IF;
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.settle_credits_of_changed_sweep_item() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.settle_credits_of_changed_sweep_leg() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
DECLARE
    item public.evm_sweep_items%ROWTYPE;
BEGIN
    SELECT * INTO item FROM public.evm_sweep_items WHERE id = NEW.evm_sweep_item_id;
    IF item.status <> 'settled' THEN
        RETURN NULL;
    END IF;
    IF public.sweep_item_handles_credits(item.id) THEN
        DELETE FROM public.unswept_deposit_credits AS credit
         WHERE credit.deposit_wallet_id = item.deposit_wallet_id AND credit.chain_asset_id = item.chain_asset_id
           AND credit.confirmed_at < item.created_at;
    ELSE
        PERFORM public.refresh_unswept_deposit_pair(item.deposit_wallet_id, item.chain_asset_id);
    END IF;
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.settle_credits_of_changed_sweep_leg() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.sweep_item_handles_credits(item_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
    SELECT COALESCE(bool_or(
               item.status = 'settled' AND NOT EXISTS (
                   SELECT 1 FROM public.evm_sweep_leg_executions AS failed
                    WHERE failed.evm_sweep_item_id = item.id
                      AND failed.attention_reason_code = 'protocol_execution_failed')
               OR item.skip_reason_code IN ('zero_balance', 'below_threshold')), FALSE)
      FROM public.evm_sweep_items AS item WHERE item.id = item_id
$$;


ALTER FUNCTION public.sweep_item_handles_credits(item_id uuid) OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.tron_sweep_expiration_has_passed(checked_intent_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
        SELECT 1
          FROM public.tron_sweep_transaction_intents AS sidecar
         WHERE sidecar.signed_transaction_intent_id = checked_intent_id
           AND public.tron_chain_time_has_passed(sidecar.blockchain_id, sidecar.expiration)
    );
$$;


ALTER FUNCTION public.tron_sweep_expiration_has_passed(checked_intent_id uuid) OWNER TO fiatless_schema_owner;

CREATE OR REPLACE FUNCTION public.validate_evm_nonce_state_network() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
          FROM public.chain_runtime_identities AS identity
         WHERE identity.blockchain_id = NEW.blockchain_id
           AND identity.namespace IN ('eip155', 'tron', 'solana', 'xrpl')
    ) THEN
        RAISE EXCEPTION 'account nonce state requires a supported EVM, Tron, Solana or XRPL network'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_evm_nonce_state_network() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.validate_evm_sweep_canonical_reorg_case_fences() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    fenced_purposes INTEGER;
    current_status TEXT;
BEGIN
    IF NEW.status <> 'resolved' THEN
        -- The principal fence is mandatory; the fee fence is a second row only
        -- when the fee account differs, so at least one must exist and the
        -- principal one must be present.
        SELECT count(*) INTO fenced_purposes
          FROM public.evm_sweep_canonical_reorg_account_fences AS fence
         WHERE fence.case_id = NEW.id AND fence.purpose = 'principal';
        IF fenced_purposes <> 1 THEN
            RAISE EXCEPTION 'unresolved EVM sweep canonical reorg case must fence its principal account'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_canonical_reorg_account_fences AS fence
          JOIN public.project_asset_accounts AS account
            ON account.id = fence.project_asset_account_id
         WHERE fence.case_id = NEW.id
           AND public.reorg_case_fences_account(fence.project_asset_account_id)
           AND (
               account.status <> 'frozen' OR account.status_reason_code IS NULL OR
               account.status_reason_code NOT IN ('outbound_canonical_reorg', 'evm_sweep_canonical_reorg')
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case account ownership and frozen state diverged'
            USING ERRCODE = '55000';
    END IF;

    SELECT status INTO current_status
      FROM public.evm_sweep_canonical_reorg_cases
     WHERE id = NEW.id;
    -- As for a payout's case: a freeze nobody owns would stop the network for good.
    IF current_status = 'resolved' AND EXISTS (
        SELECT 1
          FROM public.evm_sweep_canonical_reorg_account_fences AS fence
          JOIN public.project_asset_accounts AS account
            ON account.id = fence.project_asset_account_id
         WHERE fence.case_id = NEW.id
           AND account.status = 'frozen'
           AND account.status_reason_code IN ('outbound_canonical_reorg', 'evm_sweep_canonical_reorg')
           AND NOT public.reorg_case_fences_account(fence.project_asset_account_id)
    ) THEN
        RAISE EXCEPTION 'a resolved EVM sweep canonical reorg case must thaw the accounts only it froze'
            USING ERRCODE = '55000';
    END IF;
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.validate_evm_sweep_canonical_reorg_case_fences() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.validate_new_evm_sweep_broadcast_attempt() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    intent_fence BIGINT;
    current_status TEXT;
    current_fence BIGINT;
    current_owner TEXT;
    current_lease_expires_at TIMESTAMPTZ;
    current_attempt_count INTEGER;
BEGIN
    IF NEW.status <> 'started' OR NEW.provider_reference IS NOT NULL OR
       NEW.safe_error_code IS NOT NULL OR NEW.completed_at IS NOT NULL OR
       NEW.safe_context IS DISTINCT FROM
           '{"exact_persisted_bytes":true,"phase":"prepared_no_send"}'::jsonb THEN
        RAISE EXCEPTION 'new EVM sweep attempt must start as exact persisted bytes with no send result'
            USING ERRCODE = '23514';
    END IF;

    SELECT execution_fencing_token
      INTO intent_fence
      FROM public.evm_sweep_signed_transaction_intents
     WHERE id = NEW.signed_transaction_intent_id
       AND evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id
       AND blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR intent_fence IS DISTINCT FROM NEW.execution_fencing_token THEN
        RAISE EXCEPTION 'EVM sweep attempt fence must match its immutable signed intent'
            USING ERRCODE = '40001';
    END IF;

    IF NEW.reconciliation_case_id IS NULL AND
       NEW.reconciliation_fencing_token IS NULL THEN
        IF NEW.attempt_number <> 1 THEN
            RAISE EXCEPTION 'initial EVM sweep broadcast attempt number must be one'
                USING ERRCODE = '23514';
        END IF;
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at
          INTO current_status, current_fence, current_owner,
               current_lease_expires_at
          FROM public.evm_sweep_leg_executions
         WHERE id = NEW.evm_sweep_leg_execution_id
           AND blockchain_id = NEW.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR current_status <> 'signing' OR
           current_fence IS DISTINCT FROM NEW.execution_fencing_token OR
           current_owner IS DISTINCT FROM NEW.worker_id OR
           current_lease_expires_at IS NULL OR
           current_lease_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'EVM sweep attempt was created by a stale, expired, or non-signing worker'
                USING ERRCODE = '40001';
        END IF;
    ELSE
        IF NEW.attempt_number <= 1 THEN
            RAISE EXCEPTION 'reconciliation EVM sweep attempt number must follow the initial attempt'
                USING ERRCODE = '23514';
        END IF;
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at,
               attempt_count
          INTO current_status, current_fence, current_owner,
               current_lease_expires_at, current_attempt_count
          FROM public.evm_sweep_reconciliation_cases
         WHERE id = NEW.reconciliation_case_id
           AND signed_transaction_intent_id = NEW.signed_transaction_intent_id
           AND evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id
           AND blockchain_id = NEW.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR current_status <> 'running' OR
           current_fence IS DISTINCT FROM NEW.reconciliation_fencing_token OR
           current_owner IS DISTINCT FROM NEW.worker_id OR
           current_lease_expires_at IS NULL OR
           current_lease_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'EVM sweep attempt was created by a stale, expired, or non-running reconciliation worker'
                USING ERRCODE = '40001';
        END IF;
        -- Version 53: the fence alone numbers the attempt, since a refunded claim keeps its fence.
        IF NEW.attempt_number <> current_fence + 1 THEN
            RAISE EXCEPTION 'reconciliation EVM sweep attempt number must match its exact claim fence'
                USING ERRCODE = '40001';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_evm_sweep_broadcast_attempt() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.validate_new_evm_sweep_canonical_reorg_account_fence() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    case_status TEXT;
    case_asset UUID;
    account_status TEXT;
    account_reason TEXT;
BEGIN
    SELECT reorg.status, reorg.chain_asset_id
      INTO case_status, case_asset
      FROM public.evm_sweep_canonical_reorg_cases AS reorg
     WHERE reorg.id = NEW.case_id
       AND reorg.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR case_status = 'resolved' THEN
        RAISE EXCEPTION 'EVM sweep reorg account fence requires an unresolved case'
            USING ERRCODE = '23514';
    END IF;
    -- The principal fence is the swept asset's account. The fee fence is the
    -- native asset's account, which on a token sweep is a different account.
    IF NEW.purpose = 'principal' AND NEW.chain_asset_id IS DISTINCT FROM case_asset THEN
        RAISE EXCEPTION 'EVM sweep reorg principal fence must hold the swept asset account'
            USING ERRCODE = '23514';
    END IF;

    SELECT account.status, account.status_reason_code
      INTO account_status, account_reason
      FROM public.project_asset_accounts AS account
     WHERE account.id = NEW.project_asset_account_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    -- A payout's reorg freeze counts: the sweep leg's case joins it.
    IF NOT FOUND OR account_status <> 'frozen' OR account_reason IS NULL OR
       account_reason NOT IN ('outbound_canonical_reorg', 'evm_sweep_canonical_reorg') THEN
        RAISE EXCEPTION 'EVM sweep reorg account fence requires its matching fail-closed frozen account'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_evm_sweep_canonical_reorg_account_fence() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.validate_new_evm_sweep_canonical_reorg_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    execution_status TEXT;
    execution_source TEXT;
    execution_destination TEXT;
    execution_fee_reservation UUID;
    execution_asset UUID;
    link_transaction UUID;
    link_intent UUID;
    link_hash TEXT;
    transaction_state TEXT;
    transaction_hash TEXT;
    block_position BIGINT;
    block_hash TEXT;
    expected_generation BIGINT;
BEGIN
    IF NEW.status <> 'open' OR NEW.reappeared_at IS NOT NULL OR
       NEW.operator_attention_at IS NOT NULL OR NEW.resolved_at IS NOT NULL THEN
        RAISE EXCEPTION 'new EVM sweep canonical reorg case must start open'
            USING ERRCODE = '23514';
    END IF;

    -- The case is opened while the leg is still settled; the caller flips it to
    -- reorg_pending afterwards, inside the same transaction.
    SELECT execution.status, execution.source_address, execution.destination_address,
           execution.fee_reservation_id, execution.chain_asset_id
      INTO execution_status, execution_source, execution_destination,
           execution_fee_reservation, execution_asset
      FROM public.evm_sweep_leg_executions AS execution
     WHERE execution.id = NEW.evm_sweep_leg_execution_id
       AND execution.blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR execution_status <> 'settled' THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case requires a settled leg execution'
            USING ERRCODE = '23514';
    END IF;
    IF execution_source IS DISTINCT FROM NEW.source_address OR
       execution_destination IS DISTINCT FROM NEW.destination_address OR
       execution_fee_reservation IS DISTINCT FROM NEW.fee_reservation_id OR
       execution_asset IS DISTINCT FROM NEW.chain_asset_id THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case must describe its own execution'
            USING ERRCODE = '23514';
    END IF;

    -- The orphaned transaction must be the exact one that settled this leg.
    SELECT link.chain_transaction_id, link.signed_transaction_intent_id, link.tx_hash
      INTO link_transaction, link_intent, link_hash
      FROM public.evm_sweep_transaction_links AS link
     WHERE link.id = NEW.transaction_link_id
       AND link.evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id
       AND link.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR
       link_transaction IS DISTINCT FROM NEW.chain_transaction_id OR
       link_intent IS DISTINCT FROM NEW.signed_transaction_intent_id OR
       link_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case must cite its own settlement link'
            USING ERRCODE = '23514';
    END IF;

    SELECT transaction.state, transaction.tx_hash
      INTO transaction_state, transaction_hash
      FROM public.chain_transactions AS transaction
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id
     FOR SHARE;
    IF NOT FOUND OR transaction_state <> 'reverted' OR
       transaction_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case requires its reverted canonical transaction'
            USING ERRCODE = '23514';
    END IF;

    -- Former inclusion is copied evidence, not a claim: it must match the block
    -- the transaction actually occupied.
    SELECT block.position, block.block_hash
      INTO block_position, block_hash
      FROM public.chain_blocks AS block
     WHERE block.id = NEW.former_inclusion_block_id
       AND block.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR block_hash IS DISTINCT FROM NEW.former_inclusion_block_hash THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case former inclusion block does not match'
            USING ERRCODE = '23514';
    END IF;

    SELECT coalesce(max(existing.generation), 0) + 1
      INTO expected_generation
      FROM public.evm_sweep_canonical_reorg_cases AS existing
     WHERE existing.evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id;
    IF NEW.generation <> expected_generation THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg generation must be % , got %',
            expected_generation, NEW.generation
            USING ERRCODE = '23514';
    END IF;

    IF NEW.audit_event_id IS NOT NULL THEN
        PERFORM 1
          FROM public.audit_events AS event WHERE event.id = NEW.audit_event_id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'EVM sweep canonical reorg audit event does not exist'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_evm_sweep_canonical_reorg_case() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.validate_new_evm_sweep_fee_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
    item_status TEXT;
    session_status TEXT;
    account_status TEXT;
    native_decimals INTEGER;
    expected_atomic NUMERIC;
    lane_address TEXT;
    lane_count INTEGER := 0;
    posted_balance NUMERIC;
    held_balance NUMERIC;
BEGIN
    IF NEW.status <> 'active' THEN
        RAISE EXCEPTION 'new EVM sweep fee reservation must be active'
            USING ERRCODE = '23514';
    END IF;

    SELECT item.status, session.status
      INTO item_status, session_status
      FROM public.evm_sweep_items AS item
      JOIN public.evm_sweep_sessions AS session ON session.id = item.session_id
     WHERE item.id = NEW.evm_sweep_item_id
       AND item.blockchain_id = NEW.blockchain_id
     FOR SHARE OF item, session;
    IF NOT FOUND OR item_status NOT IN ('queued','reserved') OR
       session_status <> 'planned' THEN
        RAISE EXCEPTION 'EVM sweep fee reservation requires one planned active item'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.native_plan_id IS NOT NULL THEN
        SELECT plan.maximum_fee_atomic, asset.decimals
          INTO expected_atomic, native_decimals
          FROM public.evm_sweep_native_plans AS plan
          JOIN public.chain_assets AS asset
            ON asset.id = plan.chain_asset_id
           AND asset.blockchain_id = plan.blockchain_id
         WHERE plan.id = NEW.native_plan_id
           AND plan.evm_sweep_item_id = NEW.evm_sweep_item_id
           AND plan.blockchain_id = NEW.blockchain_id
           AND plan.chain_asset_id = NEW.native_chain_asset_id
           AND plan.plan_generation = NEW.plan_generation
           AND plan.outcome = 'native_transfer'
           AND asset.standard = 'native'
           AND asset.amount_model = 'atomic_integer'
           AND asset.decimals BETWEEN 0 AND 255
           AND NOT EXISTS (
               SELECT 1
                 FROM public.evm_sweep_native_plans AS newer
                WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
                  AND newer.plan_generation > plan.plan_generation
           )
         FOR SHARE OF plan, asset;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'EVM sweep fee reservation native plan provenance is invalid'
                USING ERRCODE = '23514';
        END IF;
        FOR lane_address IN
            SELECT plan.source_address
              FROM public.evm_sweep_native_plans AS plan
             WHERE plan.id = NEW.native_plan_id
        LOOP
            lane_count := lane_count + 1;
            PERFORM public.acquire_evm_address_lane_lock(
                NEW.blockchain_id, lane_address
            );
            IF EXISTS (
                SELECT 1
                  FROM public.active_evm_address_lanes AS lane
                 WHERE lane.blockchain_id = NEW.blockchain_id
                   AND lane.address = lane_address
            ) THEN
                RAISE EXCEPTION 'EVM address lane is already active'
                    USING ERRCODE = '40001';
            END IF;
        END LOOP;
    ELSE
        SELECT plan.aggregate_maximum_fee_atomic, asset.decimals
          INTO expected_atomic, native_decimals
          FROM public.evm_sweep_erc20_plans AS plan
          JOIN public.chain_assets AS asset
            ON asset.id = plan.native_chain_asset_id
           AND asset.blockchain_id = plan.blockchain_id
         WHERE plan.id = NEW.erc20_plan_id
           AND plan.evm_sweep_item_id = NEW.evm_sweep_item_id
           AND plan.blockchain_id = NEW.blockchain_id
           AND plan.native_chain_asset_id = NEW.native_chain_asset_id
           AND plan.plan_generation = NEW.plan_generation
           AND plan.outcome = 'token_transfer'
           AND asset.standard = 'native'
           AND asset.amount_model = 'atomic_integer'
           AND asset.decimals BETWEEN 0 AND 255
           AND NOT EXISTS (
               SELECT 1
                 FROM public.evm_sweep_erc20_plans AS newer
                WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
                  AND newer.plan_generation > plan.plan_generation
           )
         FOR SHARE OF plan, asset;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'EVM sweep fee reservation ERC-20 plan provenance is invalid'
                USING ERRCODE = '23514';
        END IF;
        FOR lane_address IN
            SELECT DISTINCT leg.from_address
              FROM public.evm_sweep_erc20_plan_legs AS leg
             WHERE leg.erc20_plan_id = NEW.erc20_plan_id
             ORDER BY leg.from_address
        LOOP
            lane_count := lane_count + 1;
            PERFORM public.acquire_evm_address_lane_lock(
                NEW.blockchain_id, lane_address
            );
            IF EXISTS (
                SELECT 1
                  FROM public.active_evm_address_lanes AS lane
                 WHERE lane.blockchain_id = NEW.blockchain_id
                   AND lane.address = lane_address
            ) THEN
                RAISE EXCEPTION 'EVM address lane is already active'
                    USING ERRCODE = '40001';
            END IF;
        END LOOP;
    END IF;

    IF lane_count = 0 OR
       NEW.amount * power(10::numeric, native_decimals) IS DISTINCT FROM expected_atomic OR
       NEW.raw_amount IS DISTINCT FROM NEW.amount::text THEN
        RAISE EXCEPTION 'EVM sweep fee reservation amount does not match exact plan maximum'
            USING ERRCODE = '23514';
    END IF;

    SELECT account.status
      INTO account_status
      FROM public.project_asset_accounts AS account
     WHERE account.id = NEW.project_asset_account_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.native_chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR account_status <> 'active' THEN
        RAISE EXCEPTION 'EVM sweep fee reservation requires an active native asset account'
            USING ERRCODE = '23514';
    END IF;

    SELECT COALESCE((SELECT balance.posted FROM public.project_asset_account_balances AS balance
                      WHERE balance.project_asset_account_id = NEW.project_asset_account_id), 0)
      INTO posted_balance;
    SELECT COALESCE(SUM(hold.amount), 0)
      INTO held_balance
      FROM public.active_project_asset_holds AS hold
     WHERE hold.project_asset_account_id = NEW.project_asset_account_id;
    IF posted_balance - held_balance < NEW.amount THEN
        RAISE EXCEPTION 'insufficient confirmed project asset balance for reservation'
            USING ERRCODE = '23514', CONSTRAINT = 'reservation_within_posted_balance';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_evm_sweep_fee_reservation() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.validate_new_evm_sweep_leg_execution() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    current_session_status TEXT;
    current_item_status TEXT;
    current_reservation_status TEXT;
    current_plan_generation BIGINT;
    current_native_plan_id UUID;
    current_erc20_plan_id UUID;
    plan_source_address TEXT;
    plan_treasury_address TEXT;
    plan_leg_count INTEGER;
    top_up_leg_id UUID;
    settled_top_up_count INTEGER;
    leg_namespace TEXT;
    folds_case BOOLEAN;
BEGIN
    IF NEW.status <> 'queued' OR NEW.max_attempts <> 20 OR
       NEW.lease_owner IS NOT NULL OR NEW.lease_acquired_at IS NOT NULL OR
       NEW.lease_expires_at IS NOT NULL OR NEW.lease_fencing_token <> 0 OR
       NEW.attempt_count <> 0 OR NEW.last_attempt_at IS NOT NULL OR
       NEW.failure_code IS NOT NULL OR NEW.attention_reason_code IS NOT NULL OR
       NEW.attention_requested_at IS NOT NULL OR NEW.cancelled_by IS NOT NULL OR
       NEW.cancel_reason_code IS NOT NULL OR NEW.cancelled_at IS NOT NULL THEN
        RAISE EXCEPTION 'new EVM sweep leg execution must start queued and unowned'
            USING ERRCODE = '23514';
    END IF;

    SELECT session.status, item.status, reservation.status,
           reservation.plan_generation,
           reservation.native_plan_id, reservation.erc20_plan_id
      INTO current_session_status, current_item_status,
           current_reservation_status, current_plan_generation,
           current_native_plan_id, current_erc20_plan_id
      FROM public.evm_sweep_sessions AS session
      JOIN public.evm_sweep_items AS item
        ON item.id = NEW.evm_sweep_item_id
       AND item.session_id = session.id
       AND item.blockchain_id = session.blockchain_id
       AND item.chain_asset_id = session.chain_asset_id
      JOIN public.evm_sweep_fee_reservations AS reservation
        ON reservation.id = NEW.fee_reservation_id
       AND reservation.evm_sweep_item_id = item.id
       AND reservation.blockchain_id = item.blockchain_id
     WHERE session.id = NEW.session_id
       AND session.blockchain_id = NEW.blockchain_id
       AND session.chain_asset_id = NEW.chain_asset_id
     FOR SHARE OF session, item, reservation;
    IF NOT FOUND OR current_session_status <> 'planned' OR
       current_item_status <> 'reserved' OR
       current_reservation_status <> 'active' OR
       current_plan_generation IS DISTINCT FROM NEW.plan_generation OR NOT (
           (
               NEW.kind = 'native_transfer' AND
               current_native_plan_id IS NOT DISTINCT FROM NEW.native_plan_id AND
               current_erc20_plan_id IS NULL
           ) OR (
               NEW.kind IN ('token_transfer','gas_top_up') AND
               current_native_plan_id IS NULL AND
               current_erc20_plan_id IS NOT DISTINCT FROM NEW.erc20_plan_id
           )
       ) THEN
        RAISE EXCEPTION 'EVM sweep leg execution must match its active exact reserved plan'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.kind IN ('token_transfer','gas_top_up') THEN
        -- The family decides whether addresses compare case-insensitively.
        -- Migration 33 case-folded BOTH sides, which is symmetric and so still
        -- matched -- but it made the comparison case-INSENSITIVE on base58check,
        -- where two addresses differing only in case are two different
        -- addresses. This pairing is what stops a token leg being signed by the
        -- treasury key and a top-up by the deposit key, so it must mean exactly
        -- what it says.
        SELECT runtime.namespace INTO leg_namespace
          FROM public.chain_runtime_identities AS runtime
         WHERE runtime.blockchain_id = NEW.blockchain_id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'EVM sweep leg execution requires a runtime identity for the network'
                USING ERRCODE = '23503';
        END IF;
        IF leg_namespace = 'eip155' THEN
            folds_case := TRUE;
        ELSIF leg_namespace = 'tron' THEN
            folds_case := FALSE;
        ELSIF leg_namespace = 'solana' THEN
            folds_case := FALSE;
        ELSE
            RAISE EXCEPTION 'EVM sweep leg execution does not support namespace %', leg_namespace
                USING ERRCODE = '55000';
        END IF;

        SELECT plan.source_address, plan.treasury_address
          INTO plan_source_address, plan_treasury_address
          FROM public.evm_sweep_erc20_plans AS plan
         WHERE plan.id = NEW.erc20_plan_id
           AND plan.blockchain_id = NEW.blockchain_id
         FOR SHARE OF plan;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'EVM sweep leg execution references no ERC-20 plan'
                USING ERRCODE = '23503';
        END IF;

        -- The address pairing the dropped foreign key used to enforce, now
        -- branched by kind. A token transfer moves the token from the source
        -- to the treasury; a gas top-up moves native the other way.
        IF NEW.kind = 'token_transfer' AND (
               (CASE WHEN folds_case THEN lower(NEW.source_address)
                     ELSE NEW.source_address END)
                   IS DISTINCT FROM
               (CASE WHEN folds_case THEN lower(plan_source_address)
                     ELSE plan_source_address END) OR
               (CASE WHEN folds_case THEN lower(NEW.destination_address)
                     ELSE NEW.destination_address END)
                   IS DISTINCT FROM
               (CASE WHEN folds_case THEN lower(plan_treasury_address)
                     ELSE plan_treasury_address END)
           ) THEN
            RAISE EXCEPTION 'EVM sweep token transfer must run from the planned source to the planned treasury'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.kind = 'gas_top_up' AND (
               (CASE WHEN folds_case THEN lower(NEW.source_address)
                     ELSE NEW.source_address END)
                   IS DISTINCT FROM
               (CASE WHEN folds_case THEN lower(plan_treasury_address)
                     ELSE plan_treasury_address END) OR
               (CASE WHEN folds_case THEN lower(NEW.destination_address)
                     ELSE NEW.destination_address END)
                   IS DISTINCT FROM
               (CASE WHEN folds_case THEN lower(plan_source_address)
                     ELSE plan_source_address END)
           ) THEN
            RAISE EXCEPTION 'EVM sweep gas top-up must run from the planned treasury to the planned source'
                USING ERRCODE = '23514';
        END IF;

        SELECT count(*) INTO plan_leg_count
          FROM public.evm_sweep_erc20_plan_legs AS leg
         WHERE leg.erc20_plan_id = NEW.erc20_plan_id
           AND leg.blockchain_id = NEW.blockchain_id;

        -- A single-leg plan has no top-up, so a top-up execution against it
        -- would be funding nobody's shortfall. A Solana SPL plan is always
        -- single-leg: a Solana transaction names its fee payer separately from
        -- the accounts it acts on, so the treasury pays for a transfer the
        -- deposit wallet authorises in ONE transaction with two signatures, and
        -- there is nothing to top up.
        IF NEW.kind = 'gas_top_up' AND plan_leg_count <> 2 THEN
            RAISE EXCEPTION 'EVM sweep gas top-up requires a two-leg plan'
                USING ERRCODE = '23514';
        END IF;

        -- Ordering. The token transfer spends the gas the top-up delivers, so
        -- it may not be created until that top-up has actually landed and
        -- settled. Anything weaker sends a transaction the source cannot pay
        -- for: it reverts, the fee is spent, and nothing is swept.
        IF NEW.kind = 'token_transfer' AND plan_leg_count = 2 THEN
            SELECT leg.id INTO top_up_leg_id
              FROM public.evm_sweep_erc20_plan_legs AS leg
             WHERE leg.erc20_plan_id = NEW.erc20_plan_id
               AND leg.blockchain_id = NEW.blockchain_id
               AND leg.kind = 'gas_top_up';
            IF top_up_leg_id IS NULL THEN
                RAISE EXCEPTION 'EVM sweep two-leg plan is missing its gas top-up leg'
                    USING ERRCODE = '23514';
            END IF;
            SELECT count(*) INTO settled_top_up_count
              FROM public.evm_sweep_leg_executions AS top_up
             WHERE top_up.erc20_plan_leg_id = top_up_leg_id
               AND top_up.erc20_plan_id = NEW.erc20_plan_id
               AND top_up.blockchain_id = NEW.blockchain_id
               AND top_up.fee_reservation_id = NEW.fee_reservation_id
               AND top_up.status = 'settled';
            IF settled_top_up_count <> 1 THEN
                RAISE EXCEPTION 'EVM sweep token transfer requires its gas top-up to be settled first'
                    USING ERRCODE = '23514';
            END IF;
        END IF;
    END IF;

    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_evm_sweep_leg_execution() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.validate_new_evm_sweep_reconciliation_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    current_execution_status TEXT;
    current_allocation_status TEXT;
    current_attempt_status TEXT;
    current_attempt_case_id UUID;
    current_attempt_number INTEGER;
BEGIN
    -- An attention case beside a broadcast leg: no block takes it at its fee, or another transaction
    -- took its nonce. It has no attempt, so no claim, locator or broadcast assertion reads it.
    IF NEW.reason_code IN ('max_fee_below_base_fee','nonce_consumed_elsewhere') THEN
        IF NEW.generation <> (CASE NEW.reason_code WHEN 'max_fee_below_base_fee' THEN 2 ELSE 3 END) OR
           NEW.broadcast_attempt_id IS NOT NULL OR NEW.status <> 'operator_attention' THEN
            RAISE EXCEPTION 'an attention case opens in attention at its reason''s generation, with no attempt'
                USING ERRCODE = '23514';
        END IF;
        -- The foreign keys already tie the intent, the leg and the chain together.
        PERFORM 1
          FROM public.evm_sweep_leg_executions
         WHERE id = NEW.evm_sweep_leg_execution_id
           AND status = 'broadcast';
        IF NOT FOUND THEN
            RAISE EXCEPTION 'an attention case needs a broadcast leg'
                USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.generation <> 1 OR NEW.status <> 'pending' OR
       NEW.max_attempts <> 20 OR
       NEW.attempt_count <> 0 OR NEW.next_attempt_at IS NULL OR
       NEW.last_attempt_at IS NOT NULL OR NEW.lease_owner IS NOT NULL OR
       NEW.lease_acquired_at IS NOT NULL OR NEW.lease_expires_at IS NOT NULL OR
       NEW.lease_fencing_token <> 0 OR NEW.last_safe_error_code IS NOT NULL OR
       NEW.last_error_at IS NOT NULL OR NEW.attention_reason_code IS NOT NULL OR
       NEW.attention_requested_at IS NOT NULL OR
       NEW.resolution_code IS NOT NULL OR NEW.resolution_actor_id IS NOT NULL OR
       NEW.resolved_at IS NOT NULL THEN
        RAISE EXCEPTION 'new EVM sweep reconciliation case must start pending and unowned'
            USING ERRCODE = '23514';
    END IF;

    SELECT execution.status, allocation.status, attempt.status,
           attempt.reconciliation_case_id, attempt.attempt_number
      INTO current_execution_status, current_allocation_status,
           current_attempt_status, current_attempt_case_id,
           current_attempt_number
      FROM public.evm_sweep_leg_executions AS execution
      JOIN public.evm_sweep_signed_transaction_intents AS intent
        ON intent.id = NEW.signed_transaction_intent_id
       AND intent.evm_sweep_leg_execution_id = execution.id
       AND intent.blockchain_id = execution.blockchain_id
      JOIN public.evm_sweep_nonce_allocations AS allocation
        ON allocation.id = intent.evm_sweep_nonce_allocation_id
       AND allocation.evm_sweep_leg_execution_id = execution.id
       AND allocation.blockchain_id = execution.blockchain_id
      JOIN public.evm_sweep_broadcast_attempts AS attempt
        ON attempt.id = NEW.broadcast_attempt_id
       AND attempt.signed_transaction_intent_id = intent.id
       AND attempt.evm_sweep_leg_execution_id = execution.id
       AND attempt.blockchain_id = execution.blockchain_id
     WHERE execution.id = NEW.evm_sweep_leg_execution_id
       AND execution.blockchain_id = NEW.blockchain_id
     FOR SHARE OF execution, allocation;
    IF NOT FOUND OR current_execution_status <> 'reconciliation_required' OR
       current_allocation_status <> 'reconciliation_required' OR
       current_attempt_status NOT IN ('rejected','ambiguous') OR
       current_attempt_case_id IS NOT NULL OR current_attempt_number <> 1 THEN
        RAISE EXCEPTION 'new EVM sweep reconciliation case requires one terminal uncertain exact signed attempt'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_evm_sweep_reconciliation_case() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.validate_new_evm_sweep_signed_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    current_status TEXT;
    current_fence BIGINT;
    current_owner TEXT;
    current_lease_expires_at TIMESTAMPTZ;
    allocation_status TEXT;
    allocation_fence BIGINT;
    allocation_owner TEXT;
    allocated_nonce NUMERIC;
    allocated_address TEXT;
BEGIN
    -- Restated verbatim from migration 26. A CREATE OR REPLACE replaces the
    -- WHOLE body, so omitting this half would silently delete the guard that
    -- refuses an intent created by a stale, expired or non-signing worker.
    SELECT status, lease_fencing_token, lease_owner, lease_expires_at
      INTO current_status, current_fence, current_owner,
           current_lease_expires_at
      FROM public.evm_sweep_leg_executions
     WHERE id = NEW.evm_sweep_leg_execution_id
       AND evm_sweep_item_id = NEW.evm_sweep_item_id
       AND blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR current_status <> 'signing' OR
       current_fence IS DISTINCT FROM NEW.execution_fencing_token OR
       current_owner IS DISTINCT FROM NEW.signed_by OR
       current_lease_expires_at IS NULL OR
       current_lease_expires_at <= clock_timestamp() THEN
        RAISE EXCEPTION 'signed EVM sweep intent was created by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;

    SELECT status, execution_fencing_token, allocated_by, nonce, address
      INTO allocation_status, allocation_fence, allocation_owner,
           allocated_nonce, allocated_address
      FROM public.evm_sweep_nonce_allocations
     WHERE id = NEW.evm_sweep_nonce_allocation_id
       AND evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id
       AND blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR allocation_status <> 'allocated' OR
       allocation_fence IS DISTINCT FROM NEW.execution_fencing_token OR
       allocation_owner IS DISTINCT FROM NEW.signed_by THEN
        RAISE EXCEPTION 'signed EVM sweep intent requires its live immutable nonce allocation'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.protocol_identity ->> 'from_address' IS DISTINCT FROM allocated_address THEN
        RAISE EXCEPTION 'signed sweep protocol identity must match its allocated source address'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.protocol = 'evm' THEN
        IF allocated_nonce IS NULL THEN
            RAISE EXCEPTION 'an EVM sweep intent requires an allocated nonce'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.protocol_identity ->> 'nonce' IS DISTINCT FROM allocated_nonce::text THEN
            RAISE EXCEPTION 'signed EVM sweep protocol identity must match its allocated nonce'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.protocol = 'tron' THEN
        IF allocated_nonce IS NOT NULL THEN
            RAISE EXCEPTION 'a Tron sweep intent must not carry an account nonce'
                USING ERRCODE = '23514';
        END IF;
        -- Tron's replay protection is the reference block plus the expiration,
        -- so those are what must be pinned into the signed evidence.
        IF NEW.protocol_identity ->> 'ref_block_number' IS NULL OR
           NEW.protocol_identity ->> 'expiration_ms' IS NULL THEN
            RAISE EXCEPTION 'a Tron sweep intent must pin its reference block and expiration'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.protocol = 'solana' THEN
        IF allocated_nonce IS NOT NULL THEN
            RAISE EXCEPTION 'a Solana sweep intent must not carry an account nonce'
                USING ERRCODE = '23514';
        END IF;
        -- The recent blockhash is the replay fence AND the expiry clock. The
        -- last valid block height is what makes non-inclusion PROVABLE rather
        -- than merely unobserved, which is the only evidence that can release a
        -- fee hold without a node round trip.
        IF NEW.protocol_identity ->> 'recent_blockhash' IS NULL OR
           NEW.protocol_identity ->> 'last_valid_block_height' IS NULL THEN
            RAISE EXCEPTION 'a Solana sweep intent must pin its recent blockhash and last valid block height'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.protocol = 'xrpl' THEN
        IF allocated_nonce IS NOT NULL THEN
            RAISE EXCEPTION 'an XRPL sweep intent must not carry an account nonce'
                USING ERRCODE = '23514';
        END IF;
        -- BOTH, and neither alone is enough. The account sequence is what makes
        -- two signings mutually exclusive on chain; the last ledger sequence is
        -- what makes a non-inclusion provable. An intent missing the first could
        -- be included twice at different sequences; one missing the second could
        -- never release its fee hold.
        IF NEW.protocol_identity ->> 'account_sequence' IS NULL OR
           NEW.protocol_identity ->> 'last_ledger_sequence' IS NULL THEN
            RAISE EXCEPTION 'an XRPL sweep intent must pin its account sequence and last ledger sequence'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported sweep intent protocol %', NEW.protocol
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_evm_sweep_signed_intent() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.validate_new_evm_sweep_transaction_link() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    intent_hash TEXT;
    execution_source TEXT;
    execution_destination TEXT;
    execution_status TEXT;
    transaction_hash TEXT;
    transaction_state TEXT;
BEGIN
    SELECT intent.tx_hash
      INTO intent_hash
      FROM public.evm_sweep_signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
       AND intent.evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id
       AND intent.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR intent_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'EVM sweep transaction link must match its immutable signed intent hash'
            USING ERRCODE = '23514';
    END IF;

    SELECT execution.source_address, execution.destination_address, execution.status
      INTO execution_source, execution_destination, execution_status
      FROM public.evm_sweep_leg_executions AS execution
     WHERE execution.id = NEW.evm_sweep_leg_execution_id
       AND execution.blockchain_id = NEW.blockchain_id
     FOR SHARE;
    IF NOT FOUND OR
       execution_source IS DISTINCT FROM NEW.source_address OR
       execution_destination IS DISTINCT FROM NEW.destination_address THEN
        RAISE EXCEPTION 'EVM sweep transaction link must match its execution addresses'
            USING ERRCODE = '23514';
    END IF;
    IF execution_status <> 'broadcast' THEN
        RAISE EXCEPTION 'only a broadcast EVM sweep execution can be linked, got %', execution_status
            USING ERRCODE = '40001';
    END IF;

    SELECT transaction.tx_hash, transaction.state
      INTO transaction_hash, transaction_state
      FROM public.chain_transactions AS transaction
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id
     FOR SHARE;
    IF NOT FOUND OR transaction_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'EVM sweep transaction link must reference the same canonical transaction hash'
            USING ERRCODE = '23514';
    END IF;
    IF transaction_state NOT IN ('detected','confirming','confirmed') THEN
        RAISE EXCEPTION 'EVM sweep transaction link requires a canonical transaction, got %', transaction_state
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_evm_sweep_transaction_link() OWNER TO fiatless_schema_owner;

CREATE OR REPLACE FUNCTION public.validate_new_outbound_canonical_reorg_account_fence() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    case_status VARCHAR(32);
    case_withdrawal UUID;
    case_generation BIGINT;
    account_status VARCHAR(16);
    account_reason VARCHAR(100);
BEGIN
    SELECT reorg.status, reorg.withdrawal_id, intent.signing_generation
      INTO case_status, case_withdrawal, case_generation
      FROM outbound_canonical_reorg_cases reorg
      JOIN signed_transaction_intents intent
        ON intent.id = reorg.signed_transaction_intent_id
     WHERE reorg.id = NEW.case_id
       AND reorg.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR case_status = 'resolved' THEN
        RAISE EXCEPTION 'account fence requires an unresolved canonical reorg case'
            USING ERRCODE = '23514';
    END IF;

    SELECT account.status, account.status_reason_code
      INTO account_status, account_reason
      FROM project_asset_accounts account
     WHERE account.id = NEW.project_asset_account_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    -- A sweep leg's reorg freeze counts: the payout's case joins it.
    IF NOT FOUND OR account_status <> 'frozen' OR account_reason IS NULL OR
       account_reason NOT IN ('outbound_canonical_reorg', 'evm_sweep_canonical_reorg') THEN
        RAISE EXCEPTION 'canonical reorg account fence requires its matching fail-closed frozen account'
            USING ERRCODE = '23514';
    END IF;

    -- The generation is the whole point. An earlier attempt's hold sits on the
    -- same account with the same purpose and was RELEASED without ever paying
    -- for this transaction; fencing against it would say this case owns money it
    -- never spent.
    IF NOT EXISTS (
        SELECT 1
          FROM withdrawal_reservations reservation
         WHERE reservation.withdrawal_id = case_withdrawal
           AND reservation.generation = case_generation
           AND reservation.project_asset_account_id = NEW.project_asset_account_id
           AND reservation.blockchain_id = NEW.blockchain_id
           AND reservation.chain_asset_id = NEW.chain_asset_id
           AND reservation.purpose = NEW.purpose
    ) THEN
        RAISE EXCEPTION 'canonical reorg account fence must own a withdrawal reservation'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_outbound_canonical_reorg_account_fence() OWNER TO fiatless_schema_owner;

CREATE OR REPLACE FUNCTION public.validate_new_outbound_canonical_reorg_case() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    withdrawal_status VARCHAR(16);
    withdrawal_transaction_id UUID;
    withdrawal_tx_hash TEXT;
    transaction_hash TEXT;
    transaction_state VARCHAR(16);
    intent_protocol VARCHAR(16);
    intent_tx_hash TEXT;
    intent_nonce_id UUID;
    block_position BIGINT;
    block_hash TEXT;
    expected_generation BIGINT;
    duplicate_case outbound_canonical_reorg_cases%ROWTYPE;
BEGIN
    IF NEW.status <> 'open' OR NEW.reappeared_at IS NOT NULL OR
       NEW.operator_attention_at IS NOT NULL OR NEW.resolved_at IS NOT NULL THEN
        RAISE EXCEPTION 'new outbound canonical reorg case must start open'
            USING ERRCODE = '23514';
    END IF;

    SELECT withdrawal.status, withdrawal.chain_transaction_id, withdrawal.tx_hash
      INTO withdrawal_status, withdrawal_transaction_id, withdrawal_tx_hash
      FROM withdrawals withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id
       AND withdrawal.blockchain_id = NEW.blockchain_id
       AND withdrawal.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR withdrawal_status IS DISTINCT FROM NEW.former_withdrawal_status OR
       withdrawal_tx_hash IS DISTINCT FROM NEW.tx_hash OR NOT (
           withdrawal_transaction_id IS NOT DISTINCT FROM NEW.chain_transaction_id OR
           (NEW.former_withdrawal_status = 'broadcast' AND withdrawal_transaction_id IS NULL)
       ) THEN
        RAISE EXCEPTION 'canonical reorg case must preserve the exact linked withdrawal evidence'
            USING ERRCODE = '23514';
    END IF;

    SELECT transaction.tx_hash, transaction.state
      INTO transaction_hash, transaction_state
      FROM chain_transactions transaction
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR transaction_hash IS DISTINCT FROM NEW.tx_hash OR transaction_state <> 'reverted' THEN
        RAISE EXCEPTION 'canonical reorg case requires its exact reverted chain transaction'
            USING ERRCODE = '23514';
    END IF;

    -- The protocol is read but not tested against a literal. The nonce comparison
    -- below carries the family rule already: the intent table CHECKs that an
    -- allocation exists exactly on 'evm', so equality with the intent's own value
    -- admits an EVM case only with its allocation and a non-EVM case only with
    -- NULL. Naming 'evm' here as well is what kept every other protocol out.
    SELECT intent.protocol, intent.tx_hash, intent.evm_nonce_allocation_id
      INTO intent_protocol, intent_tx_hash, intent_nonce_id
      FROM signed_transaction_intents intent
     WHERE intent.id = NEW.signed_transaction_intent_id
       AND intent.withdrawal_id = NEW.withdrawal_id
       AND intent.blockchain_id = NEW.blockchain_id
       AND intent.chain_asset_id = NEW.chain_asset_id;
    IF NOT FOUND OR intent_tx_hash IS DISTINCT FROM NEW.tx_hash OR
       intent_nonce_id IS DISTINCT FROM NEW.evm_nonce_allocation_id THEN
        RAISE EXCEPTION
            'canonical reorg case requires the exact signed % intent and its nonce evidence',
            COALESCE(intent_protocol, 'unknown')
            USING ERRCODE = '23514';
    END IF;

    IF NEW.evm_nonce_allocation_id IS NOT NULL AND NOT EXISTS (
        SELECT 1
          FROM evm_nonce_allocations allocation
         WHERE allocation.id = NEW.evm_nonce_allocation_id
           AND allocation.withdrawal_id = NEW.withdrawal_id
           AND allocation.blockchain_id = NEW.blockchain_id
    ) THEN
        RAISE EXCEPTION 'canonical reorg nonce evidence does not match the withdrawal'
            USING ERRCODE = '23514';
    END IF;

    SELECT block.position, block.block_hash
      INTO block_position, block_hash
      FROM chain_blocks block
     WHERE block.id = NEW.former_inclusion_block_id
       AND block.blockchain_id = NEW.blockchain_id
       AND block.status IN ('canonical', 'orphaned');
    IF NOT FOUND OR block_position IS DISTINCT FROM NEW.former_inclusion_position OR
       block_hash IS DISTINCT FROM NEW.former_inclusion_block_hash THEN
        RAISE EXCEPTION 'canonical reorg former inclusion coordinates do not match the retained block'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.audit_event_id IS NOT NULL THEN
        PERFORM 1
          FROM audit_events audit
         WHERE audit.id = NEW.audit_event_id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'canonical reorg audit event does not exist'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT * INTO duplicate_case
      FROM outbound_canonical_reorg_cases existing
     WHERE existing.withdrawal_id = NEW.withdrawal_id
       AND existing.generation = NEW.generation;
    IF FOUND THEN
        IF duplicate_case.blockchain_id IS DISTINCT FROM NEW.blockchain_id OR
           duplicate_case.chain_asset_id IS DISTINCT FROM NEW.chain_asset_id OR
           duplicate_case.chain_transaction_id IS DISTINCT FROM NEW.chain_transaction_id OR
           duplicate_case.signed_transaction_intent_id IS DISTINCT FROM NEW.signed_transaction_intent_id OR
           duplicate_case.evm_nonce_allocation_id IS DISTINCT FROM NEW.evm_nonce_allocation_id OR
           duplicate_case.generation IS DISTINCT FROM NEW.generation OR
           duplicate_case.tx_hash IS DISTINCT FROM NEW.tx_hash OR
           duplicate_case.former_withdrawal_status IS DISTINCT FROM NEW.former_withdrawal_status OR
           duplicate_case.former_transaction_state IS DISTINCT FROM NEW.former_transaction_state OR
           duplicate_case.former_inclusion_block_id IS DISTINCT FROM NEW.former_inclusion_block_id OR
           duplicate_case.former_inclusion_position IS DISTINCT FROM NEW.former_inclusion_position OR
           duplicate_case.reason_code IS DISTINCT FROM NEW.reason_code THEN
            RAISE EXCEPTION 'canonical reorg generation replay conflicts with different evidence'
                USING ERRCODE = '23505';
        END IF;
        RETURN NEW;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_cases existing
         WHERE existing.withdrawal_id = NEW.withdrawal_id
           AND existing.status <> 'resolved'
    ) THEN
        RAISE EXCEPTION 'withdrawal already has an unresolved canonical reorg case'
            USING ERRCODE = '55000';
    END IF;

    SELECT COALESCE(MAX(existing.generation), 0) + 1
      INTO expected_generation
      FROM outbound_canonical_reorg_cases existing
     WHERE existing.withdrawal_id = NEW.withdrawal_id;
    IF NEW.generation IS DISTINCT FROM expected_generation THEN
        RAISE EXCEPTION 'canonical reorg generation must increment exactly once'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_outbound_canonical_reorg_case() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.validate_new_solana_sweep_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    intent_hash TEXT;
    intent_protocol TEXT;
    intent_blockhash TEXT;
    intent_horizon TEXT;
BEGIN
    SELECT intent.tx_hash, intent.protocol,
           intent.protocol_identity ->> 'recent_blockhash',
           intent.protocol_identity ->> 'last_valid_block_height'
      INTO intent_hash, intent_protocol, intent_blockhash, intent_horizon
      FROM public.evm_sweep_signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'a Solana sweep intent record requires its signed intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'solana' THEN
        RAISE EXCEPTION 'a Solana sweep intent record cannot describe a % intent',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_hash IS DISTINCT FROM NEW.transaction_hash THEN
        RAISE EXCEPTION 'a Solana sweep intent record must carry its signed intent hash'
            USING ERRCODE = '23514';
    END IF;
    -- The two copies of the replay fence must agree. They are written by one
    -- statement pair from one signed transaction, so a disagreement means a bug
    -- rather than a race — and the consequence of letting it through is that the
    -- no-send proof fires against a window the signed bytes do not have.
    IF intent_blockhash IS DISTINCT FROM NEW.recent_blockhash THEN
        RAISE EXCEPTION 'a Solana sweep intent record must carry its signed blockhash'
            USING ERRCODE = '23514';
    END IF;
    IF intent_horizon IS DISTINCT FROM NEW.last_valid_block_height::text THEN
        RAISE EXCEPTION 'a Solana sweep intent record must carry its signed blockhash horizon'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_solana_sweep_transaction_intent() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.validate_new_tron_sweep_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    intent_hash TEXT;
    intent_protocol TEXT;
BEGIN
    SELECT intent.tx_hash, intent.protocol
      INTO intent_hash, intent_protocol
      FROM public.evm_sweep_signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'a Tron sweep intent record requires its signed intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'tron' THEN
        RAISE EXCEPTION 'a Tron sweep intent record cannot describe a % intent',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_hash IS DISTINCT FROM NEW.transaction_hash THEN
        RAISE EXCEPTION 'a Tron sweep intent record must carry its signed intent hash'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_tron_sweep_transaction_intent() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.validate_new_xrpl_sweep_account_reserve() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    observation_address TEXT;
    network_namespace TEXT;
BEGIN
    SELECT observation.source_address
      INTO observation_address
      FROM public.evm_sweep_balance_observations AS observation
     WHERE observation.id = NEW.balance_observation_id
       AND observation.evm_sweep_item_id = NEW.evm_sweep_item_id
       AND observation.blockchain_id = NEW.blockchain_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'an XRPL sweep reserve record requires its balance observation'
            USING ERRCODE = '23503';
    END IF;
    -- Compared EXACTLY. XRPL addresses are case-significant base58check, so
    -- folding either side would produce a string no valid address equals and the
    -- mismatch would go unnoticed until a plan was already committed.
    IF observation_address IS DISTINCT FROM NEW.account_address THEN
        RAISE EXCEPTION 'an XRPL sweep reserve record must describe its observation''s account'
            USING ERRCODE = '23514';
    END IF;

    SELECT runtime.namespace
      INTO network_namespace
      FROM public.chain_runtime_identities AS runtime
     WHERE runtime.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'an XRPL sweep reserve record requires a runtime identity for the network'
            USING ERRCODE = '23503';
    END IF;
    IF network_namespace <> 'xrpl' THEN
        RAISE EXCEPTION 'an XRPL sweep reserve record cannot describe a % network', network_namespace
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_xrpl_sweep_account_reserve() OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.validate_new_xrpl_sweep_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    intent_hash TEXT;
    intent_protocol TEXT;
    intent_sequence TEXT;
    intent_last_ledger TEXT;
    intent_from TEXT;
BEGIN
    SELECT intent.tx_hash, intent.protocol,
           intent.protocol_identity ->> 'account_sequence',
           intent.protocol_identity ->> 'last_ledger_sequence',
           intent.protocol_identity ->> 'from_address'
      INTO intent_hash, intent_protocol, intent_sequence,
           intent_last_ledger, intent_from
      FROM public.evm_sweep_signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'an XRPL sweep intent record requires its signed intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'xrpl' THEN
        RAISE EXCEPTION 'an XRPL sweep intent record cannot describe a % intent',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_hash IS DISTINCT FROM NEW.transaction_hash THEN
        RAISE EXCEPTION 'an XRPL sweep intent record must carry its signed intent hash'
            USING ERRCODE = '23514';
    END IF;
    IF intent_from IS DISTINCT FROM NEW.source_address THEN
        RAISE EXCEPTION 'an XRPL sweep intent record must carry its signed source address'
            USING ERRCODE = '23514';
    END IF;
    -- Written by one statement pair from one signed transaction, so a
    -- disagreement means a bug rather than a race -- and the consequence of
    -- letting it through is that the no-send proof fires against a window the
    -- signed bytes do not have.
    IF intent_sequence IS DISTINCT FROM NEW.account_sequence::text THEN
        RAISE EXCEPTION 'an XRPL sweep intent record must carry its signed account sequence'
            USING ERRCODE = '23514';
    END IF;
    IF intent_last_ledger IS DISTINCT FROM NEW.last_ledger_sequence::text THEN
        RAISE EXCEPTION 'an XRPL sweep intent record must carry its signed last ledger sequence'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_xrpl_sweep_transaction_intent() OWNER TO fiatless_schema_owner;

CREATE OR REPLACE FUNCTION public.validate_outbound_canonical_reorg_account_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    current_status VARCHAR(16);
    current_reason VARCHAR(100);
    owned BOOLEAN;
BEGIN
    SELECT status, status_reason_code
      INTO current_status, current_reason
      FROM project_asset_accounts
     WHERE id = NEW.id;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;

    -- A payout's and a sweep leg's cases hold one freeze between them, under either word.
    owned := public.reorg_case_fences_account(NEW.id);
    IF owned AND (
        current_status <> 'frozen' OR current_reason IS NULL OR
        current_reason NOT IN ('outbound_canonical_reorg', 'evm_sweep_canonical_reorg')
    ) THEN
        RAISE EXCEPTION 'account with an unresolved canonical reorg owner must remain fail-closed frozen'
            USING ERRCODE = '55000';
    END IF;
    IF current_status = 'frozen' AND
       current_reason IN ('outbound_canonical_reorg', 'evm_sweep_canonical_reorg') AND NOT owned THEN
        RAISE EXCEPTION 'canonical reorg account freeze requires an unresolved ownership link'
            USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.validate_outbound_canonical_reorg_account_state() OWNER TO fiatless_schema_owner;

CREATE OR REPLACE FUNCTION public.validate_outbound_canonical_reorg_case_fences() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    current_status VARCHAR(32);
    case_generation BIGINT;
BEGIN
    SELECT status INTO current_status
      FROM outbound_canonical_reorg_cases
     WHERE id = NEW.id;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;

    SELECT intent.signing_generation INTO case_generation
      FROM signed_transaction_intents intent
     WHERE intent.id = NEW.signed_transaction_intent_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'canonical reorg case lost the signed intent it names'
            USING ERRCODE = '55000';
    END IF;

    IF current_status <> 'resolved' AND EXISTS (
        SELECT 1 FROM withdrawals withdrawal WHERE withdrawal.id = NEW.withdrawal_id AND withdrawal.kind = 'payout'
    ) THEN
        IF NOT EXISTS (
            SELECT 1
              FROM outbound_canonical_reorg_account_fences fence
             WHERE fence.case_id = NEW.id
        ) OR EXISTS (
            SELECT 1
              FROM withdrawal_reservations reservation
             WHERE reservation.withdrawal_id = NEW.withdrawal_id
               AND reservation.generation = case_generation
               AND NOT EXISTS (
                   SELECT 1
                     FROM outbound_canonical_reorg_account_fences fence
                    WHERE fence.case_id = NEW.id
                      AND fence.project_asset_account_id = reservation.project_asset_account_id
                      AND fence.purpose = reservation.purpose
               )
        ) THEN
            RAISE EXCEPTION 'unresolved canonical reorg case must fence every reservation account'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_account_fences fence
          JOIN project_asset_accounts account ON account.id = fence.project_asset_account_id
         WHERE fence.case_id = NEW.id
           AND public.reorg_case_fences_account(fence.project_asset_account_id)
           AND (
               account.status <> 'frozen' OR account.status_reason_code IS NULL OR
               account.status_reason_code NOT IN ('outbound_canonical_reorg', 'evm_sweep_canonical_reorg')
           )
    ) THEN
        RAISE EXCEPTION 'canonical reorg case account ownership and frozen state diverged'
            USING ERRCODE = '55000';
    END IF;

    -- A freeze no open case of either kind owns would stop the network for good.
    IF current_status = 'resolved' AND EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_account_fences fence
          JOIN project_asset_accounts account ON account.id = fence.project_asset_account_id
         WHERE fence.case_id = NEW.id
           AND account.status = 'frozen'
           AND account.status_reason_code IN ('outbound_canonical_reorg', 'evm_sweep_canonical_reorg')
           AND NOT public.reorg_case_fences_account(fence.project_asset_account_id)
    ) THEN
        RAISE EXCEPTION 'a resolved canonical reorg case must thaw the accounts only it froze'
            USING ERRCODE = '55000';
    END IF;
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.validate_outbound_canonical_reorg_case_fences() OWNER TO fiatless_schema_owner;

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
    rollup_fee_atomic numeric DEFAULT 0 NOT NULL,
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_addresses CHECK ((from_address <> to_address)),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_dependency CHECK (((depends_on_leg_id IS NULL) OR (depends_on_leg_id <> id))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_anchor CHECK (
CASE fee_mode
    WHEN 'tron_resource'::text THEN ((fee_observed_block_hash ~ '^[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0000000000000000000000000000000000000000000000000000000000000000'::text))
    ELSE ((fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text))
END),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_mode CHECK (((fee_mode)::text = ANY (ARRAY[('legacy'::character varying)::text, ('eip1559'::character varying)::text, ('tron_resource'::character varying)::text, ('solana_lamports'::character varying)::text]))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_shape CHECK (((((fee_mode)::text = 'legacy'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit > 0) AND (legacy_gas_price_atomic > (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic = (((gas_limit)::numeric * legacy_gas_price_atomic) + rollup_fee_atomic))) OR (((fee_mode)::text = 'eip1559'::text) AND (gas_limit > 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic > (0)::numeric) AND (max_fee_per_gas_atomic >= max_priority_fee_atomic) AND (maximum_fee_atomic = (((gas_limit)::numeric * max_fee_per_gas_atomic) + rollup_fee_atomic))) OR (((fee_mode)::text = 'tron_resource'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)) OR (((fee_mode)::text = 'solana_lamports'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_from_address_shape CHECK ((((from_address ~ '^0x[0-9a-f]{40}$'::text) OR (from_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (from_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (from_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (from_address <> '0x0000000000000000000000000000000000000000'::text) AND (from_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (from_address <> '11111111111111111111111111111111'::text) AND (from_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (from_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (from_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_gas_limit CHECK ((gas_limit >= 0)),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_kind_shape CHECK (((((kind)::text = 'gas_top_up'::text) AND (ordinal = 0) AND (depends_on_leg_id IS NULL) AND (value_atomic > (0)::numeric) AND (octet_length(calldata) = 0)) OR (((kind)::text = 'token_transfer'::text) AND (value_atomic = (0)::numeric) AND (octet_length(calldata) = ANY (ARRAY[10, 68])) AND (((ordinal = 0) AND (depends_on_leg_id IS NULL)) OR ((ordinal = 1) AND (depends_on_leg_id IS NOT NULL)))))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_legacy_price CHECK ((((legacy_gas_price_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (legacy_gas_price_atomic >= (0)::numeric) AND (legacy_gas_price_atomic = trunc(legacy_gas_price_atomic)) AND (legacy_gas_price_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_max_fee_per_gas CHECK ((((max_fee_per_gas_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (max_fee_per_gas_atomic >= (0)::numeric) AND (max_fee_per_gas_atomic = trunc(max_fee_per_gas_atomic)) AND (max_fee_per_gas_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_maximum_fee CHECK ((((maximum_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (maximum_fee_atomic > (0)::numeric) AND (maximum_fee_atomic = trunc(maximum_fee_atomic)) AND (maximum_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_observed_base_fee CHECK ((((fee_observed_base_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (fee_observed_base_fee_atomic >= (0)::numeric) AND (fee_observed_base_fee_atomic = trunc(fee_observed_base_fee_atomic)) AND (fee_observed_base_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_priority_fee CHECK ((((max_priority_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (max_priority_fee_atomic >= (0)::numeric) AND (max_priority_fee_atomic = trunc(max_priority_fee_atomic)) AND (max_priority_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_rollup_fee CHECK ((((rollup_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (rollup_fee_atomic >= (0)::numeric) AND (rollup_fee_atomic = trunc(rollup_fee_atomic)) AND (rollup_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric) AND ((rollup_fee_atomic = (0)::numeric) OR ((fee_mode)::text = ANY (ARRAY['legacy'::text, 'eip1559'::text]))))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_to_address_shape CHECK ((((to_address ~ '^0x[0-9a-f]{40}$'::text) OR (to_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (to_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (to_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (to_address <> '0x0000000000000000000000000000000000000000'::text) AND (to_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (to_address <> '11111111111111111111111111111111'::text) AND (to_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (to_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (to_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_value CHECK ((((value_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (value_atomic >= (0)::numeric) AND (value_atomic = trunc(value_atomic)) AND (value_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT evm_sweep_erc20_plan_legs_calldata_digest_check CHECK ((calldata_digest ~ '^sha256:[0-9a-f]{64}$'::text)),
    CONSTRAINT evm_sweep_erc20_plan_legs_fee_observed_block_position_check CHECK ((fee_observed_block_position >= 0)),
    CONSTRAINT evm_sweep_erc20_plan_legs_fee_provider_check CHECK (((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT evm_sweep_erc20_plan_legs_kind_check CHECK (((kind)::text = ANY (ARRAY[('gas_top_up'::character varying)::text, ('token_transfer'::character varying)::text]))),
    CONSTRAINT evm_sweep_erc20_plan_legs_ordinal_check CHECK (((ordinal >= 0) AND (ordinal <= 1)))
);


ALTER TABLE public.evm_sweep_erc20_plan_legs OWNER TO fiatless_schema_owner;

CREATE TABLE public.evm_sweep_fee_reservations (
    id uuid NOT NULL,
    evm_sweep_item_id uuid NOT NULL,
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
    CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle CHECK (((((status)::text = 'active'::text) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NULL) AND (settlement_posting_id IS NULL)) OR (((status)::text = 'released'::text) AND (release_reason_code IS NOT NULL) AND ((release_reason_code)::text = ANY (ARRAY[('session_cancelled'::character varying)::text, ('expired_without_inclusion'::character varying)::text, ('preparation_attempts_exhausted'::character varying)::text, ('rejected_before_send'::character varying)::text, ('gas_top_up_failed'::character varying)::text, ('nonce_consumed_elsewhere'::character varying)::text, ('plan_expired_unsigned'::character varying)::text])) AND (released_by IS NOT NULL) AND (btrim((released_by)::text) <> ''::text) AND (terminal_at IS NOT NULL) AND (updated_at >= terminal_at) AND (settlement_posting_id IS NULL)) OR (((status)::text = 'consumed'::text) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NOT NULL) AND (updated_at >= terminal_at)))),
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

CREATE TABLE public.evm_sweep_leg_executions (
    id uuid NOT NULL,
    evm_sweep_item_id uuid NOT NULL,
    session_id uuid NOT NULL,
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

COMMENT ON COLUMN public.evm_sweep_leg_executions.destination_address IS 'Logical beneficiary: the native recipient, the ERC-20 treasury, or — for a gas top-up — the source wallet being funded. The ERC-20 plan leg retains the transaction-envelope token contract.';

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
    rollup_fee_atomic numeric DEFAULT 0 NOT NULL,
    CONSTRAINT ck_evm_sweep_native_plans_addresses CHECK ((source_address <> destination_address)),
    CONSTRAINT ck_evm_sweep_native_plans_amount CHECK ((((amount_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (amount_atomic >= (0)::numeric) AND (amount_atomic = trunc(amount_atomic)) AND (amount_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_balance_ceiling CHECK ((((balance_ceiling_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (balance_ceiling_atomic >= (0)::numeric) AND (balance_ceiling_atomic = trunc(balance_ceiling_atomic)) AND (balance_ceiling_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_destination_address_shape CHECK ((((destination_address ~ '^0x[0-9a-f]{40}$'::text) OR (destination_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (destination_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (destination_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (destination_address <> '0x0000000000000000000000000000000000000000'::text) AND (destination_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (destination_address <> '11111111111111111111111111111111'::text) AND (destination_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (destination_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (destination_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT ck_evm_sweep_native_plans_fee_mode CHECK (((fee_mode)::text = ANY (ARRAY[('none'::character varying)::text, ('legacy'::character varying)::text, ('eip1559'::character varying)::text, ('tron_resource'::character varying)::text, ('solana_lamports'::character varying)::text, ('xrpl_drops'::character varying)::text]))),
    CONSTRAINT ck_evm_sweep_native_plans_fee_quote_started_at CHECK (((((fee_mode)::text = 'none'::text) AND (fee_quote_started_at IS NULL)) OR (((fee_mode)::text <> 'none'::text) AND (fee_quote_started_at IS NOT NULL) AND (fee_quote_started_at <= planned_at)))),
    CONSTRAINT ck_evm_sweep_native_plans_fee_shape CHECK (((((fee_mode)::text = 'none'::text) AND ((fee_policy)::text = 'none'::text) AND ((fee_provider)::text = ''::text) AND (fee_policy_digest = ''::text) AND (fee_observed_block_position = 0) AND (fee_observed_block_hash = ''::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic = (0)::numeric)) OR (((fee_mode)::text = 'legacy'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit > 0) AND (legacy_gas_price_atomic > (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic = (((gas_limit)::numeric * legacy_gas_price_atomic) + rollup_fee_atomic))) OR (((fee_mode)::text = 'eip1559'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (gas_limit > 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic > (0)::numeric) AND (max_fee_per_gas_atomic >= max_priority_fee_atomic) AND (maximum_fee_atomic = (((gas_limit)::numeric * max_fee_per_gas_atomic) + rollup_fee_atomic))) OR (((fee_mode)::text = 'tron_resource'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)) OR (((fee_mode)::text = 'solana_lamports'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)) OR (((fee_mode)::text = 'xrpl_drops'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^[0-9A-F]{64}$'::text) AND (fee_observed_block_hash <> '0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)))),
    CONSTRAINT ck_evm_sweep_native_plans_generation CHECK ((plan_generation > 0)),
    CONSTRAINT ck_evm_sweep_native_plans_legacy_price CHECK ((((legacy_gas_price_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (legacy_gas_price_atomic >= (0)::numeric) AND (legacy_gas_price_atomic = trunc(legacy_gas_price_atomic)) AND (legacy_gas_price_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_max_fee_per_gas CHECK ((((max_fee_per_gas_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (max_fee_per_gas_atomic >= (0)::numeric) AND (max_fee_per_gas_atomic = trunc(max_fee_per_gas_atomic)) AND (max_fee_per_gas_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_maximum_fee CHECK ((((maximum_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (maximum_fee_atomic >= (0)::numeric) AND (maximum_fee_atomic = trunc(maximum_fee_atomic)) AND (maximum_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_minimum CHECK ((((minimum_sweep_amount_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (minimum_sweep_amount_atomic > (0)::numeric) AND (minimum_sweep_amount_atomic = trunc(minimum_sweep_amount_atomic)) AND (minimum_sweep_amount_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_observed_base_fee CHECK ((((fee_observed_base_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (fee_observed_base_fee_atomic >= (0)::numeric) AND (fee_observed_base_fee_atomic = trunc(fee_observed_base_fee_atomic)) AND (fee_observed_base_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_outcome CHECK (((((outcome)::text = 'zero_balance'::text) AND (balance_ceiling_atomic = (0)::numeric) AND ((fee_mode)::text = 'none'::text) AND (amount_atomic = (0)::numeric)) OR (((outcome)::text = 'below_threshold'::text) AND (balance_ceiling_atomic > (0)::numeric) AND (amount_atomic = (0)::numeric)) OR (((outcome)::text = 'native_transfer'::text) AND (balance_ceiling_atomic > (0)::numeric) AND ((fee_mode)::text <> ALL (ARRAY[('none'::character varying)::text, ('solana_lamports'::character varying)::text])) AND (amount_atomic > (0)::numeric) AND (balance_ceiling_atomic = ((retain_amount_atomic + maximum_fee_atomic) + amount_atomic))) OR (((outcome)::text = 'native_transfer'::text) AND (balance_ceiling_atomic > (0)::numeric) AND ((fee_mode)::text = 'solana_lamports'::text) AND (amount_atomic > (0)::numeric) AND (balance_ceiling_atomic = (retain_amount_atomic + amount_atomic))))),
    CONSTRAINT ck_evm_sweep_native_plans_priority_fee CHECK ((((max_priority_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (max_priority_fee_atomic >= (0)::numeric) AND (max_priority_fee_atomic = trunc(max_priority_fee_atomic)) AND (max_priority_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_retain CHECK ((((retain_amount_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (retain_amount_atomic >= (0)::numeric) AND (retain_amount_atomic = trunc(retain_amount_atomic)) AND (retain_amount_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT ck_evm_sweep_native_plans_rollup_fee CHECK ((((rollup_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (rollup_fee_atomic >= (0)::numeric) AND (rollup_fee_atomic = trunc(rollup_fee_atomic)) AND (rollup_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric) AND ((rollup_fee_atomic = (0)::numeric) OR ((fee_mode)::text = ANY (ARRAY['legacy'::text, 'eip1559'::text]))))),
    CONSTRAINT ck_evm_sweep_native_plans_source_address_shape CHECK ((((source_address ~ '^0x[0-9a-f]{40}$'::text) OR (source_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (source_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (source_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (source_address <> '0x0000000000000000000000000000000000000000'::text) AND (source_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (source_address <> '11111111111111111111111111111111'::text) AND (source_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (source_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text))),
    CONSTRAINT evm_sweep_native_plans_eip155_chain_id_check CHECK ((eip155_chain_id > 0)),
    CONSTRAINT evm_sweep_native_plans_fee_observed_block_position_check CHECK ((fee_observed_block_position >= 0)),
    CONSTRAINT evm_sweep_native_plans_fee_policy_check CHECK (((fee_policy)::text = ANY (ARRAY[('none'::character varying)::text, ('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text]))),
    CONSTRAINT evm_sweep_native_plans_gas_limit_check CHECK ((gas_limit >= 0)),
    CONSTRAINT evm_sweep_native_plans_outcome_check CHECK (((outcome)::text = ANY (ARRAY[('zero_balance'::character varying)::text, ('below_threshold'::character varying)::text, ('native_transfer'::character varying)::text]))),
    CONSTRAINT evm_sweep_native_plans_sweep_policy_digest_check CHECK ((btrim(sweep_policy_digest) <> ''::text))
);


ALTER TABLE public.evm_sweep_native_plans OWNER TO fiatless_schema_owner;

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
    CONSTRAINT ck_evm_sweep_nonce_allocations_lifecycle CHECK (((((status)::text = 'allocated'::text) AND (signed_at IS NULL) AND (broadcast_at IS NULL) AND (terminal_at IS NULL)) OR (((status)::text = 'signed'::text) AND (signed_at IS NOT NULL) AND (broadcast_at IS NULL) AND (terminal_at IS NULL)) OR (((status)::text = 'broadcast'::text) AND (signed_at IS NOT NULL) AND (broadcast_at IS NOT NULL) AND (terminal_at IS NULL)) OR (((status)::text = 'reconciliation_required'::text) AND (signed_at IS NOT NULL) AND (terminal_at IS NULL)) OR (((status)::text = 'confirmed'::text) AND (signed_at IS NOT NULL) AND (broadcast_at IS NOT NULL) AND (terminal_at IS NOT NULL)) OR ((status IN ('replaced', 'operator_attention', 'expired_unsent')) AND (signed_at IS NOT NULL) AND (terminal_at IS NOT NULL)))),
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
    CONSTRAINT evm_sweep_signed_transaction_intents_tx_hash_check CHECK (
CASE protocol
    WHEN 'evm'::text THEN (tx_hash ~ '^0x[0-9a-f]{64}$'::text)
    ELSE (btrim(tx_hash) <> ''::text)
END)
);


ALTER TABLE public.evm_sweep_signed_transaction_intents OWNER TO fiatless_schema_owner;

COMMENT ON TABLE public.evm_sweep_signed_transaction_intents IS 'Immutable EVM sweep bytes. Network hash and byte-digest uniqueness is enforced within the sweep family; cross-family withdrawal/sweep collision arbitration remains an explicit pre-mainnet ADR and migration gate.';

CREATE OR REPLACE VIEW public.active_evm_address_lanes AS
 SELECT DISTINCT blockchain_id,
    address,
    owner_kind,
    owner_id
   FROM ( SELECT withdrawal.blockchain_id,
                CASE
                    WHEN ((runtime.namespace)::text = 'eip155'::text) THEN lower(COALESCE(withdrawal.source_address, (signer.main_address)::text))
                    ELSE COALESCE(withdrawal.source_address, (signer.main_address)::text)
                END AS address,
            'withdrawal'::text AS owner_kind,
            withdrawal.id AS owner_id
           FROM ((public.withdrawals withdrawal
             JOIN public.chain_signer_bindings signer ON ((signer.blockchain_id = withdrawal.blockchain_id)))
             LEFT JOIN public.chain_runtime_identities runtime ON ((runtime.blockchain_id = withdrawal.blockchain_id)))
          WHERE ((withdrawal.status)::text = 'signing'::text)
        UNION ALL
         SELECT allocation.blockchain_id,
            allocation.address,
            'withdrawal'::text AS owner_kind,
            allocation.withdrawal_id AS owner_id
           FROM public.evm_nonce_allocations allocation
          WHERE ((allocation.status)::text = ANY (ARRAY[('allocated'::character varying)::text, ('signed'::character varying)::text, ('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text]))
        UNION ALL
         SELECT reservation.blockchain_id,
            plan.source_address,
            'sweep'::text AS owner_kind,
            reservation.evm_sweep_item_id AS owner_id
           FROM (public.evm_sweep_fee_reservations reservation
             JOIN public.evm_sweep_native_plans plan ON ((plan.id = reservation.native_plan_id)))
          WHERE ((reservation.status)::text = 'active'::text)
        UNION ALL
         SELECT reservation.blockchain_id,
            leg.from_address,
            'sweep'::text AS owner_kind,
            reservation.evm_sweep_item_id AS owner_id
           FROM (public.evm_sweep_fee_reservations reservation
             JOIN public.evm_sweep_erc20_plan_legs leg ON ((leg.erc20_plan_id = reservation.erc20_plan_id)))
          WHERE (((reservation.status)::text = 'active'::text) AND (NOT (EXISTS ( SELECT 1
                   FROM public.evm_sweep_leg_executions settled
                  WHERE ((settled.fee_reservation_id = reservation.id) AND (settled.leg_ordinal = leg.ordinal) AND (settled.erc20_plan_leg_id = leg.id) AND (((settled.status)::text = 'settled'::text) OR (((settled.kind)::text = 'gas_top_up'::text) AND ((settled.status)::text = 'operator_attention'::text) AND (EXISTS ( SELECT 1
                           FROM (public.evm_sweep_nonce_allocations allocation
                             JOIN public.evm_sweep_signed_transaction_intents intent ON ((intent.evm_sweep_nonce_allocation_id = allocation.id)))
                          WHERE ((allocation.evm_sweep_leg_execution_id = settled.id) AND public.evm_nonce_consumed_elsewhere(allocation.blockchain_id, allocation.address, allocation.nonce, intent.tx_hash)))))))))))
        UNION ALL
         SELECT allocation.blockchain_id,
            allocation.address,
            'sweep'::text AS owner_kind,
            execution.evm_sweep_item_id AS owner_id
           FROM (public.evm_sweep_nonce_allocations allocation
             JOIN public.evm_sweep_leg_executions execution ON (((execution.id = allocation.evm_sweep_leg_execution_id) AND (execution.blockchain_id = allocation.blockchain_id))))
          WHERE ((allocation.status)::text = ANY (ARRAY[('allocated'::character varying)::text, ('signed'::character varying)::text, ('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text, ('operator_attention'::character varying)::text]))) lane;


ALTER VIEW public.active_evm_address_lanes OWNER TO fiatless_schema_owner;

CREATE OR REPLACE VIEW public.active_evm_nonce_lanes AS
 SELECT allocation.nonce_state_id,
    allocation.blockchain_id,
    allocation.address,
    'withdrawal'::text AS owner_kind,
    allocation.withdrawal_id AS owner_id
   FROM public.evm_nonce_allocations allocation
  WHERE ((allocation.status)::text = ANY (ARRAY[('allocated'::character varying)::text, ('signed'::character varying)::text, ('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text]))
UNION ALL
 SELECT allocation.nonce_state_id,
    allocation.blockchain_id,
    allocation.address,
    'sweep'::text AS owner_kind,
    allocation.evm_sweep_leg_execution_id AS owner_id
   FROM public.evm_sweep_nonce_allocations allocation
  WHERE ((allocation.status)::text = ANY (ARRAY[('allocated'::character varying)::text, ('signed'::character varying)::text, ('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text, ('operator_attention'::character varying)::text]));


ALTER VIEW public.active_evm_nonce_lanes OWNER TO fiatless_schema_owner;

CREATE OR REPLACE VIEW public.active_project_asset_holds AS
 SELECT reservation.project_asset_account_id,
    reservation.blockchain_id,
    reservation.chain_asset_id,
    reservation.amount,
    reservation.raw_amount,
    'withdrawal'::text AS hold_kind,
    reservation.id AS hold_id,
    reservation.withdrawal_id AS owner_id,
    reservation.created_at
   FROM public.withdrawal_reservations reservation
  WHERE ((reservation.status)::text = 'active'::text)
UNION ALL
 SELECT reservation.project_asset_account_id,
    reservation.blockchain_id,
    reservation.native_chain_asset_id AS chain_asset_id,
    reservation.amount,
    reservation.raw_amount,
    'evm_sweep_fee'::text AS hold_kind,
    reservation.id AS hold_id,
    reservation.evm_sweep_item_id AS owner_id,
    reservation.created_at
   FROM public.evm_sweep_fee_reservations reservation
  WHERE ((reservation.status)::text = 'active'::text);


ALTER VIEW public.active_project_asset_holds OWNER TO fiatless_schema_owner;

CREATE TABLE public.evm_sweep_transaction_links (
    id uuid NOT NULL,
    evm_sweep_leg_execution_id uuid NOT NULL,
    signed_transaction_intent_id uuid CONSTRAINT evm_sweep_transaction_links_signed_transaction_intent__not_null NOT NULL,
    chain_transaction_id uuid NOT NULL,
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
    CONSTRAINT evm_sweep_transaction_links_tx_hash_check CHECK ((btrim(tx_hash) <> ''::text))
);


ALTER TABLE public.evm_sweep_transaction_links OWNER TO fiatless_schema_owner;

CREATE OR REPLACE VIEW public.deposit_gap_outflows AS
SELECT reading.id AS deposit_gap_id, credit.id AS credit_id, credit.credit_tx_hash,
       spend.tx_hash, spend.inclusion_position AS block_position, spend.block_time
  FROM (SELECT gap.id, gap.deposit_wallet_id, gap.chain_asset_id, gap.blockchain_id, gap.position AS to_position,
               gap.delta
          FROM public.deposit_gap_incidents AS gap WHERE gap.kind = 'ledger_above_chain') AS reading
  LEFT JOIN LATERAL (
        SELECT credit.id, credit.credit_tx_hash FROM public.deposit_gap_incidents AS credit
         WHERE credit.deposit_wallet_id = reading.deposit_wallet_id AND credit.chain_asset_id = reading.chain_asset_id
           AND credit.status = 'credited' AND credit.delta = -reading.delta
         ORDER BY credit.closed_at DESC, credit.id LIMIT 1) AS credit ON true
  LEFT JOIN LATERAL (
        SELECT landed.tx_hash, landed.inclusion_position, landed.block_time
          FROM (
	SELECT movement.chain_transaction_id FROM (
	SELECT effect.id, effect.amount, effect.wallet_id, effect.address, transaction.id AS chain_transaction_id,
	       transaction.blockchain_id, event.block_position < holder.history_floor_position AS before_floor
	  FROM public.deposit_wallets AS holder
	  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = holder.blockchain_id
	 CROSS JOIN LATERAL (
	       SELECT effect.id, effect.amount, effect.wallet_id, effect.address, effect.event_id, effect.blockchain_id,
	              effect.kind
	         FROM public.chain_effects AS effect
	        WHERE effect.chain_asset_id = reading.chain_asset_id
	          AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(holder.address) ELSE holder.address END
	       OFFSET 0) AS effect
	 CROSS JOIN LATERAL (
	       SELECT event.chain_transaction_id, event.blockchain_id, event.status, event.finality, event.block_position
	         FROM public.chain_events AS event WHERE event.id = effect.event_id OFFSET 0) AS event
	 CROSS JOIN LATERAL (
	       SELECT transaction.id, transaction.blockchain_id, transaction.state
	         FROM public.chain_transactions AS transaction WHERE transaction.id = event.chain_transaction_id
	       OFFSET 0) AS transaction
	 WHERE holder.id = reading.deposit_wallet_id AND effect.blockchain_id = holder.blockchain_id
	   AND effect.kind IN ('balance_delta', 'fee') AND event.blockchain_id = effect.blockchain_id
	   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
	   AND transaction.blockchain_id = event.blockchain_id AND transaction.state = 'confirmed'
	   AND event.block_position <= reading.to_position) AS movement
	 WHERE movement.amount < 0 AND movement.before_floor IS NOT TRUE AND NOT (movement.wallet_id IS NOT NULL
	OR EXISTS (SELECT 1 FROM project_asset_postings AS posting WHERE posting.chain_effect_id = movement.id)
	OR EXISTS (SELECT 1 FROM evm_sweep_transaction_links AS link
	             JOIN project_chain_transaction_roles AS visibility
	               ON visibility.chain_transaction_id = link.chain_transaction_id
	              AND visibility.blockchain_id = link.blockchain_id
	            WHERE link.chain_transaction_id = movement.chain_transaction_id
	              AND link.blockchain_id = movement.blockchain_id
	              AND btrim(movement.address) IN (link.source_address, link.destination_address))
	OR EXISTS (SELECT 1 FROM (SELECT public.effect_address_spelling(runtime.namespace, COALESCE(moved.source_address, signer.main_address))
	       AS source, public.effect_address_spelling(runtime.namespace, moved.destination_address) AS destination
	  FROM (SELECT landed.blockchain_id, landed.tx_hash FROM chain_transactions AS landed
	         WHERE landed.id = movement.chain_transaction_id OFFSET 0) AS landed
	 CROSS JOIN LATERAL (SELECT intent.withdrawal_id, intent.blockchain_id FROM signed_transaction_intents AS intent
	        WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
	 CROSS JOIN LATERAL (SELECT moved.blockchain_id, moved.kind, moved.source_address, moved.destination_address
	          FROM withdrawals AS moved WHERE moved.id = intent.withdrawal_id OFFSET 0) AS moved
	 CROSS JOIN LATERAL (SELECT signer.main_address FROM chain_signer_bindings AS signer
	        WHERE signer.blockchain_id = landed.blockchain_id OFFSET 0) AS signer
	  LEFT JOIN LATERAL (SELECT runtime.namespace FROM chain_runtime_identities AS runtime
	        WHERE runtime.blockchain_id = landed.blockchain_id OFFSET 0) AS runtime ON true
	 WHERE intent.blockchain_id = landed.blockchain_id AND moved.blockchain_id = landed.blockchain_id
	   AND moved.kind <> 'payout'
	 LIMIT 1) AS leg
	            WHERE btrim(movement.address) IN (leg.source, leg.destination)
	              AND EXISTS (SELECT 1 FROM project_chain_transaction_roles AS visibility
	                           WHERE visibility.chain_transaction_id = movement.chain_transaction_id
	                             AND visibility.blockchain_id = movement.blockchain_id)))
	OFFSET 0) AS uncounted
         CROSS JOIN LATERAL (
               SELECT spent.tx_hash, spent.inclusion_position, block.block_time
                 FROM public.chain_transactions AS spent
                 LEFT JOIN public.chain_blocks AS block ON block.id = spent.inclusion_block_id
                WHERE spent.id = uncounted.chain_transaction_id) AS landed
         ORDER BY landed.inclusion_position DESC, landed.tx_hash LIMIT 1) AS spend ON true;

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
    CONSTRAINT evm_sweep_balance_observations_block_hash_check CHECK (
CASE
    WHEN (eip155_chain_id IS NOT NULL) THEN ((block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text))
    WHEN (source_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) THEN ((block_hash ~ '^[0-9a-f]{64}$'::text) AND (block_hash <> '0000000000000000000000000000000000000000000000000000000000000000'::text))
    ELSE (btrim(block_hash) <> ''::text)
END),
    CONSTRAINT evm_sweep_balance_observations_block_position_check CHECK ((block_position >= 0)),
    CONSTRAINT evm_sweep_balance_observations_checkpoint_version_check CHECK ((checkpoint_version > 0)),
    CONSTRAINT evm_sweep_balance_observations_eip155_chain_id_check CHECK ((eip155_chain_id > 0)),
    CONSTRAINT evm_sweep_balance_observations_node_balance_atomic_check CHECK ((((node_balance_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (node_balance_atomic >= (0)::numeric) AND (node_balance_atomic = trunc(node_balance_atomic)) AND (node_balance_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric))),
    CONSTRAINT evm_sweep_balance_observations_provider_check CHECK (((provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text))
);


ALTER TABLE public.evm_sweep_balance_observations OWNER TO fiatless_schema_owner;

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
    CONSTRAINT ck_evm_sweep_broadcast_attempts_result CHECK (((((status)::text = 'started'::text) AND (completed_at IS NULL) AND (provider_reference IS NULL) AND (safe_error_code IS NULL)) OR (((status)::text = 'accepted'::text) AND (completed_at IS NOT NULL) AND (provider_reference IS NOT NULL) AND (btrim(provider_reference) <> ''::text) AND (safe_error_code IS NULL)) OR ((status IN ('rejected', 'ambiguous')) AND (completed_at IS NOT NULL) AND (provider_reference IS NULL) AND (safe_error_code IS NOT NULL) AND ((safe_error_code)::text ~ '^[a-z][a-z0-9_]{0,99}$'::text)))),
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

CREATE TABLE public.evm_sweep_canonical_reorg_account_fences (
    case_id uuid NOT NULL,
    project_asset_account_id uuid CONSTRAINT evm_sweep_canonical_reorg_acc_project_asset_account_id_not_null NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid CONSTRAINT evm_sweep_canonical_reorg_account_fence_chain_asset_id_not_null NOT NULL,
    purpose character varying(16) NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT evm_sweep_canonical_reorg_account_fences_purpose_check CHECK (((purpose)::text = ANY (ARRAY[('principal'::character varying)::text, ('network_fee'::character varying)::text])))
);


ALTER TABLE public.evm_sweep_canonical_reorg_account_fences OWNER TO fiatless_schema_owner;

COMMENT ON TABLE public.evm_sweep_canonical_reorg_account_fences IS 'Append-only ownership of frozen project asset accounts by unresolved EVM sweep reorg cases.';

CREATE TABLE public.evm_sweep_canonical_reorg_cases (
    id uuid NOT NULL,
    evm_sweep_leg_execution_id uuid CONSTRAINT evm_sweep_canonical_reorg_c_evm_sweep_leg_execution_id_not_null NOT NULL,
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
    superseded_reason_code character varying(64),
    superseded_audit_event_id uuid,
    reinclusion_fee_amount numeric,
    reinclusion_fee_posting_id uuid,
    CONSTRAINT ck_evm_sweep_canonical_reorg_case_lifecycle CHECK ((((superseded_reason_code IS NULL) AND (superseded_audit_event_id IS NULL) AND ((((status)::text = 'open'::text) AND (reappeared_at IS NULL) AND (operator_attention_at IS NULL) AND (resolved_at IS NULL) AND (attention_reason_code IS NULL)) OR (((status)::text = 'reappeared'::text) AND (reappeared_at IS NOT NULL) AND (operator_attention_at IS NULL) AND (resolved_at IS NULL) AND (attention_reason_code IS NULL)) OR (((status)::text = 'operator_attention'::text) AND (operator_attention_at IS NOT NULL) AND (resolved_at IS NULL) AND (attention_reason_code IS NOT NULL)) OR (((status)::text = 'resolved'::text) AND (resolved_at IS NOT NULL) AND (reappeared_at IS NOT NULL) AND (operator_attention_at IS NULL) AND (attention_reason_code IS NULL)))) OR (((status)::text = 'resolved'::text) AND (resolved_at IS NOT NULL) AND (superseded_reason_code IS NOT NULL) AND ((superseded_reason_code)::text ~ '^[a-z][a-z0-9_]*$'::text) AND (superseded_audit_event_id IS NOT NULL)))),
    CONSTRAINT ck_evm_sweep_canonical_reorg_cases_destination_address_shape CHECK ((((destination_address ~ '^0x[0-9a-f]{40}$'::text) OR (destination_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) OR (destination_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'::text) OR (destination_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text)) AND (destination_address <> '0x0000000000000000000000000000000000000000'::text) AND (destination_address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'::text) AND (destination_address <> '11111111111111111111111111111111'::text) AND (destination_address <> '1nc1nerator11111111111111111111111111111111'::text) AND (destination_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'::text) AND (destination_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'::text) AND (destination_address <> source_address))),
    CONSTRAINT ck_evm_sweep_canonical_reorg_cases_reinclusion_fee CHECK ((((reinclusion_fee_amount IS NULL) AND (reinclusion_fee_posting_id IS NULL)) OR ((reinclusion_fee_amount IS NOT NULL) AND ((status)::text = 'resolved'::text) AND (superseded_reason_code IS NULL) AND ((reinclusion_fee_amount)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (reinclusion_fee_amount >= (0)::numeric)))),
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
    CONSTRAINT evm_sweep_canonical_reorg_cases_tx_hash_check CHECK ((btrim(tx_hash) <> ''::text))
);


ALTER TABLE public.evm_sweep_canonical_reorg_cases OWNER TO fiatless_schema_owner;

COMMENT ON TABLE public.evm_sweep_canonical_reorg_cases IS 'Durable fail-closed overlay for a settled EVM sweep leg orphaned by a canonical reorg.';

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
    CONSTRAINT evm_sweep_erc20_balance_observations_block_hash_check CHECK (
CASE
    WHEN (eip155_chain_id IS NOT NULL) THEN ((block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text))
    WHEN (source_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text) THEN ((block_hash ~ '^[0-9a-f]{64}$'::text) AND (block_hash <> '0000000000000000000000000000000000000000000000000000000000000000'::text))
    ELSE (btrim(block_hash) <> ''::text)
END),
    CONSTRAINT evm_sweep_erc20_balance_observations_block_position_check CHECK ((block_position >= 0)),
    CONSTRAINT evm_sweep_erc20_balance_observations_checkpoint_version_check CHECK ((checkpoint_version > 0)),
    CONSTRAINT evm_sweep_erc20_balance_observations_eip155_chain_id_check CHECK ((eip155_chain_id > 0)),
    CONSTRAINT evm_sweep_erc20_balance_observations_provider_check CHECK (((provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text))
);


ALTER TABLE public.evm_sweep_erc20_balance_observations OWNER TO fiatless_schema_owner;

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

CREATE TABLE public.evm_sweep_fee_settlements (
    id uuid NOT NULL,
    fee_reservation_id uuid NOT NULL,
    evm_sweep_leg_execution_id uuid NOT NULL,
    project_asset_posting_id uuid,
    blockchain_id uuid NOT NULL,
    amount numeric NOT NULL,
    settled_by character varying(255) NOT NULL,
    settled_at timestamp(6) with time zone NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT ck_evm_sweep_fee_settlements_posting_matches_amount CHECK ((((amount > (0)::numeric) AND (project_asset_posting_id IS NOT NULL)) OR ((amount = (0)::numeric) AND (project_asset_posting_id IS NULL)))),
    CONSTRAINT evm_sweep_fee_settlements_amount_check CHECK ((amount >= (0)::numeric)),
    CONSTRAINT evm_sweep_fee_settlements_check CHECK ((settled_at >= (created_at - '00:10:00'::interval))),
    CONSTRAINT evm_sweep_fee_settlements_settled_by_check CHECK ((btrim((settled_by)::text) <> ''::text))
);


ALTER TABLE public.evm_sweep_fee_settlements OWNER TO fiatless_schema_owner;

CREATE TABLE public.evm_sweep_items (
    id uuid NOT NULL,
    session_id uuid NOT NULL,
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

CREATE TABLE public.evm_sweep_reconciliation_cases (
    id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    evm_sweep_leg_execution_id uuid CONSTRAINT evm_sweep_reconciliation_ca_evm_sweep_leg_execution_id_not_null NOT NULL,
    signed_transaction_intent_id uuid CONSTRAINT evm_sweep_reconciliation_ca_signed_transaction_intent__not_null NOT NULL,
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
    created_by character varying(255) NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    resolution_code character varying(100),
    resolution_actor_id character varying(255),
    resolved_at timestamp(6) with time zone,
    CONSTRAINT ck_evm_sweep_reconciliation_attempts CHECK ((attempt_count <= max_attempts)),
    CONSTRAINT ck_evm_sweep_reconciliation_attention CHECK (((((status)::text = 'operator_attention'::text) AND (attention_reason_code IS NOT NULL) AND (btrim((attention_reason_code)::text) <> ''::text) AND (attention_requested_at IS NOT NULL) AND (next_attempt_at IS NULL)) OR (((status)::text = 'resolved'::text) AND (((attention_reason_code IS NULL) AND (attention_requested_at IS NULL)) OR ((attention_reason_code IS NOT NULL) AND (btrim((attention_reason_code)::text) <> ''::text) AND (attention_requested_at IS NOT NULL)))) OR ((status NOT IN ('operator_attention', 'resolved')) AND (attention_reason_code IS NULL) AND (attention_requested_at IS NULL)))),
    CONSTRAINT ck_evm_sweep_reconciliation_error CHECK ((((last_safe_error_code IS NULL) AND (last_error_at IS NULL)) OR ((last_safe_error_code IS NOT NULL) AND ((last_safe_error_code)::text ~ '^[a-z][a-z0-9_]{0,99}$'::text) AND (last_error_at IS NOT NULL)))),
    CONSTRAINT ck_evm_sweep_reconciliation_lease CHECK (((((status)::text = 'running'::text) AND (lease_owner IS NOT NULL) AND (btrim((lease_owner)::text) <> ''::text) AND (lease_acquired_at IS NOT NULL) AND (lease_expires_at IS NOT NULL) AND (lease_expires_at > lease_acquired_at) AND (lease_fencing_token > 0) AND (attempt_count > 0) AND (last_attempt_at IS NOT NULL)) OR (((status)::text <> 'running'::text) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)))),
    CONSTRAINT ck_evm_sweep_reconciliation_queue CHECK (((((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('retry'::character varying)::text])) AND (next_attempt_at IS NOT NULL)) OR (((status)::text <> ALL (ARRAY[('pending'::character varying)::text, ('retry'::character varying)::text])) AND (next_attempt_at IS NULL)))),
    CONSTRAINT ck_evm_sweep_reconciliation_resolution CHECK (((((status)::text = 'resolved'::text) AND (resolution_code IS NOT NULL) AND (resolution_code IN ('observed_exact_transaction', 'rebroadcast_accepted', 'nonce_consumed_elsewhere', 'expired_unsent')) AND (resolution_actor_id IS NOT NULL) AND (btrim((resolution_actor_id)::text) <> ''::text) AND (resolved_at IS NOT NULL)) OR (((status)::text <> 'resolved'::text) AND (resolution_code IS NULL) AND (resolution_actor_id IS NULL) AND (resolved_at IS NULL)))),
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

CREATE TABLE public.evm_sweep_sessions (
    id uuid NOT NULL,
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
    CONSTRAINT ck_evm_sweep_sessions_cancellation CHECK (((((status)::text = 'cancelled'::text) AND (cancelled_by IS NOT NULL) AND (btrim((cancelled_by)::text) <> ''::text) AND (cancel_reason_code IS NOT NULL) AND ((cancel_reason_code)::text = 'cancelled_before_sign'::text) AND (cancelled_at IS NOT NULL) AND (cancelled_at >= created_at) AND (updated_at >= cancelled_at) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)) OR (((status)::text <> 'cancelled'::text) AND (cancelled_by IS NULL) AND (cancel_reason_code IS NULL) AND (cancelled_at IS NULL)))),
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
    CONSTRAINT tron_sweep_transaction_intents_transaction_hash_check CHECK (((transaction_hash ~ '^[0-9a-f]{64}$'::text) AND (transaction_hash <> repeat('0'::text, 64))))
);


ALTER TABLE public.tron_sweep_transaction_intents OWNER TO fiatless_schema_owner;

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

COMMENT ON TABLE public.xrpl_sweep_account_reserves IS 'Immutable XRP reserve evidence for one sweep balance observation: what the account held, how many objects it owned, and the network parameters, all read together.';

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
    CONSTRAINT xrpl_sweep_transaction_intents_transaction_hash_check CHECK (((transaction_hash ~ '^[0-9A-F]{64}$'::text) AND (transaction_hash <> repeat('0'::text, 64))))
);


ALTER TABLE public.xrpl_sweep_transaction_intents OWNER TO fiatless_schema_owner;

ALTER TABLE ONLY public.evm_sweep_balance_observations
    ADD CONSTRAINT evm_sweep_balance_observations_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.evm_sweep_broadcast_attempts
    ADD CONSTRAINT evm_sweep_broadcast_attempts_attempt_token_key UNIQUE (attempt_token);

ALTER TABLE ONLY public.evm_sweep_broadcast_attempts
    ADD CONSTRAINT evm_sweep_broadcast_attempts_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_account_fences
    ADD CONSTRAINT evm_sweep_canonical_reorg_account_fences_pkey PRIMARY KEY (case_id, project_asset_account_id, purpose);

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT evm_sweep_canonical_reorg_cases_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT evm_sweep_erc20_balance_observations_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT evm_sweep_erc20_plan_legs_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT evm_sweep_erc20_plans_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT evm_sweep_fee_reservations_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT evm_sweep_fee_reservations_reservation_token_key UNIQUE (reservation_token);

ALTER TABLE ONLY public.evm_sweep_fee_settlements
    ADD CONSTRAINT evm_sweep_fee_settlements_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.evm_sweep_items
    ADD CONSTRAINT evm_sweep_items_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT evm_sweep_leg_executions_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.evm_sweep_native_plans
    ADD CONSTRAINT evm_sweep_native_plans_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.evm_sweep_nonce_allocations
    ADD CONSTRAINT evm_sweep_nonce_allocations_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT evm_sweep_reconciliation_cases_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.evm_sweep_sessions
    ADD CONSTRAINT evm_sweep_sessions_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT evm_sweep_signed_transaction_intents_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.evm_sweep_transaction_links
    ADD CONSTRAINT evm_sweep_transaction_links_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.solana_sweep_transaction_intents
    ADD CONSTRAINT solana_sweep_transaction_intents_pkey PRIMARY KEY (signed_transaction_intent_id);

ALTER TABLE ONLY public.tron_sweep_transaction_intents
    ADD CONSTRAINT tron_sweep_transaction_intents_pkey PRIMARY KEY (signed_transaction_intent_id);

ALTER TABLE ONLY public.evm_sweep_balance_observations
    ADD CONSTRAINT uq_evm_sweep_balance_observations_evidence UNIQUE (evm_sweep_item_id, block_id, confirmation_policy_id, confirmation_policy_version);

ALTER TABLE ONLY public.evm_sweep_balance_observations
    ADD CONSTRAINT uq_evm_sweep_balance_observations_id_item_network UNIQUE (id, evm_sweep_item_id, blockchain_id);

ALTER TABLE ONLY public.evm_sweep_broadcast_attempts
    ADD CONSTRAINT uq_evm_sweep_broadcast_attempt_number UNIQUE (signed_transaction_intent_id, attempt_number);

ALTER TABLE ONLY public.evm_sweep_broadcast_attempts
    ADD CONSTRAINT uq_evm_sweep_broadcast_attempts_identity UNIQUE (id, signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id);

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_account_fences
    ADD CONSTRAINT uq_evm_sweep_canonical_reorg_account_fence_purpose UNIQUE (case_id, purpose);

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT uq_evm_sweep_canonical_reorg_case_generation UNIQUE (evm_sweep_leg_execution_id, generation);

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT uq_evm_sweep_canonical_reorg_case_scope UNIQUE (id, blockchain_id);

ALTER TABLE ONLY public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT uq_evm_sweep_erc20_execution_leg UNIQUE (id, erc20_plan_id, blockchain_id, ordinal, kind, from_address);

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT uq_evm_sweep_erc20_execution_plan UNIQUE (id, evm_sweep_item_id, blockchain_id, token_chain_asset_id, plan_generation, source_address, treasury_address);

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT uq_evm_sweep_erc20_observations_evidence UNIQUE (evm_sweep_item_id, block_id, confirmation_policy_id, confirmation_policy_version);

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT uq_evm_sweep_erc20_observations_identity UNIQUE (id, evm_sweep_item_id, blockchain_id);

ALTER TABLE ONLY public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT uq_evm_sweep_erc20_plan_legs_identity UNIQUE (id, erc20_plan_id);

ALTER TABLE ONLY public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT uq_evm_sweep_erc20_plan_legs_kind UNIQUE (erc20_plan_id, kind);

ALTER TABLE ONLY public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT uq_evm_sweep_erc20_plan_legs_ordinal UNIQUE (erc20_plan_id, ordinal);

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT uq_evm_sweep_erc20_plans_execution_identity UNIQUE (id, evm_sweep_item_id, blockchain_id, token_chain_asset_id, plan_generation);

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT uq_evm_sweep_erc20_plans_generation UNIQUE (evm_sweep_item_id, plan_generation);

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT uq_evm_sweep_erc20_plans_identity UNIQUE (id, blockchain_id);

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT uq_evm_sweep_erc20_plans_observation UNIQUE (erc20_balance_observation_id);

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT uq_evm_sweep_fee_res_execution_identity UNIQUE (id, evm_sweep_item_id, blockchain_id);

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT uq_evm_sweep_fee_reservations_item UNIQUE (evm_sweep_item_id);

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT uq_evm_sweep_fee_reservations_settlement UNIQUE (settlement_posting_id);

ALTER TABLE ONLY public.evm_sweep_fee_settlements
    ADD CONSTRAINT uq_evm_sweep_fee_settlements_execution UNIQUE (evm_sweep_leg_execution_id);

ALTER TABLE ONLY public.evm_sweep_fee_settlements
    ADD CONSTRAINT uq_evm_sweep_fee_settlements_posting UNIQUE (project_asset_posting_id);

ALTER TABLE ONLY public.evm_sweep_items
    ADD CONSTRAINT uq_evm_sweep_items_execution_identity UNIQUE (id, session_id, blockchain_id, chain_asset_id);

ALTER TABLE ONLY public.evm_sweep_items
    ADD CONSTRAINT uq_evm_sweep_items_id_blockchain UNIQUE (id, blockchain_id);

ALTER TABLE ONLY public.evm_sweep_items
    ADD CONSTRAINT uq_evm_sweep_items_id_network_asset UNIQUE (id, blockchain_id, chain_asset_id);

ALTER TABLE ONLY public.evm_sweep_items
    ADD CONSTRAINT uq_evm_sweep_items_session_wallet UNIQUE (session_id, deposit_wallet_id);

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT uq_evm_sweep_leg_executions_fee_leg UNIQUE (fee_reservation_id, leg_ordinal);

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT uq_evm_sweep_leg_executions_item_identity UNIQUE (id, evm_sweep_item_id, blockchain_id);

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT uq_evm_sweep_leg_executions_network_identity UNIQUE (id, blockchain_id);

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT uq_evm_sweep_leg_executions_plan_leg UNIQUE (evm_sweep_item_id, plan_generation, leg_ordinal);

ALTER TABLE ONLY public.evm_sweep_native_plans
    ADD CONSTRAINT uq_evm_sweep_native_execution_plan UNIQUE (id, evm_sweep_item_id, blockchain_id, chain_asset_id, plan_generation, source_address, destination_address);

ALTER TABLE ONLY public.evm_sweep_native_plans
    ADD CONSTRAINT uq_evm_sweep_native_plans_generation UNIQUE (evm_sweep_item_id, plan_generation);

ALTER TABLE ONLY public.evm_sweep_native_plans
    ADD CONSTRAINT uq_evm_sweep_native_plans_observation UNIQUE (balance_observation_id);

ALTER TABLE ONLY public.evm_sweep_nonce_allocations
    ADD CONSTRAINT uq_evm_sweep_nonce_allocations_execution_generation UNIQUE (evm_sweep_leg_execution_id, generation);

ALTER TABLE ONLY public.evm_sweep_nonce_allocations
    ADD CONSTRAINT uq_evm_sweep_nonce_allocations_fence UNIQUE (nonce_state_id, allocation_fencing_token);

ALTER TABLE ONLY public.evm_sweep_nonce_allocations
    ADD CONSTRAINT uq_evm_sweep_nonce_allocations_generation_identity UNIQUE (id, evm_sweep_leg_execution_id, blockchain_id, generation);

ALTER TABLE ONLY public.evm_sweep_nonce_allocations
    ADD CONSTRAINT uq_evm_sweep_nonce_allocations_identity UNIQUE (id, evm_sweep_leg_execution_id, blockchain_id);

ALTER TABLE ONLY public.evm_sweep_nonce_allocations
    ADD CONSTRAINT uq_evm_sweep_nonce_allocations_nonce UNIQUE (nonce_state_id, nonce);

ALTER TABLE ONLY public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT uq_evm_sweep_reconciliation_generation UNIQUE (signed_transaction_intent_id, generation);

ALTER TABLE ONLY public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT uq_evm_sweep_reconciliation_identity UNIQUE (id, signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id);

ALTER TABLE ONLY public.evm_sweep_sessions
    ADD CONSTRAINT uq_evm_sweep_sessions_identity UNIQUE (id, blockchain_id, chain_asset_id);

ALTER TABLE ONLY public.evm_sweep_sessions
    ADD CONSTRAINT uq_evm_sweep_sessions_request UNIQUE (request_token);

ALTER TABLE ONLY public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT uq_evm_sweep_signed_intents_allocation UNIQUE (evm_sweep_nonce_allocation_id);

ALTER TABLE ONLY public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT uq_evm_sweep_signed_intents_execution_generation UNIQUE (evm_sweep_leg_execution_id, signing_generation);

ALTER TABLE ONLY public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT uq_evm_sweep_signed_intents_identity UNIQUE (id, evm_sweep_leg_execution_id, blockchain_id);

ALTER TABLE ONLY public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT uq_evm_sweep_signed_intents_network_bytes UNIQUE (blockchain_id, signed_transaction_sha256);

ALTER TABLE ONLY public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT uq_evm_sweep_signed_intents_network_hash UNIQUE (blockchain_id, tx_hash);

ALTER TABLE ONLY public.evm_sweep_transaction_links
    ADD CONSTRAINT uq_evm_sweep_transaction_links_execution UNIQUE (evm_sweep_leg_execution_id);

ALTER TABLE ONLY public.evm_sweep_transaction_links
    ADD CONSTRAINT uq_evm_sweep_transaction_links_intent UNIQUE (signed_transaction_intent_id);

ALTER TABLE ONLY public.evm_sweep_transaction_links
    ADD CONSTRAINT uq_evm_sweep_transaction_links_transaction UNIQUE (chain_transaction_id, blockchain_id);

ALTER TABLE ONLY public.solana_sweep_transaction_intents
    ADD CONSTRAINT uq_solana_sweep_transaction_intents_identity UNIQUE (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id);

ALTER TABLE ONLY public.tron_sweep_transaction_intents
    ADD CONSTRAINT uq_tron_sweep_transaction_intents_identity UNIQUE (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id);

ALTER TABLE ONLY public.xrpl_sweep_transaction_intents
    ADD CONSTRAINT uq_xrpl_sweep_transaction_intents_identity UNIQUE (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id);

ALTER TABLE ONLY public.xrpl_sweep_account_reserves
    ADD CONSTRAINT xrpl_sweep_account_reserves_pkey PRIMARY KEY (balance_observation_id);

ALTER TABLE ONLY public.xrpl_sweep_transaction_intents
    ADD CONSTRAINT xrpl_sweep_transaction_intents_pkey PRIMARY KEY (signed_transaction_intent_id);

CREATE INDEX idx_evm_sweep_balance_observations_item ON public.evm_sweep_balance_observations USING btree (evm_sweep_item_id, observed_at DESC);

CREATE INDEX idx_evm_sweep_broadcast_attempts_started ON public.evm_sweep_broadcast_attempts USING btree (started_at, id) WHERE ((status)::text = 'started'::text);

CREATE INDEX idx_evm_sweep_canonical_reorg_account_fences_owner ON public.evm_sweep_canonical_reorg_account_fences USING btree (project_asset_account_id, case_id, purpose);

CREATE INDEX idx_evm_sweep_canonical_reorg_cases_open ON public.evm_sweep_canonical_reorg_cases USING btree (status, detected_at, id) WHERE ((status)::text <> 'resolved'::text);

CREATE INDEX idx_evm_sweep_canonical_reorg_cases_transaction ON public.evm_sweep_canonical_reorg_cases USING btree (chain_transaction_id, generation);

CREATE INDEX idx_evm_sweep_erc20_observations_item ON public.evm_sweep_erc20_balance_observations USING btree (evm_sweep_item_id, observed_at DESC);

CREATE INDEX idx_evm_sweep_erc20_plans_observation ON public.evm_sweep_erc20_plans USING btree (erc20_balance_observation_id, planned_at DESC);

CREATE INDEX idx_evm_sweep_fee_reservations_account_active ON public.evm_sweep_fee_reservations USING btree (project_asset_account_id, created_at, id) WHERE ((status)::text = 'active'::text);

CREATE INDEX idx_evm_sweep_fee_settlements_reservation ON public.evm_sweep_fee_settlements USING btree (fee_reservation_id);

CREATE INDEX idx_evm_sweep_items_queued ON public.evm_sweep_items USING btree (blockchain_id, id) WHERE ((status)::text = 'queued'::text);

CREATE INDEX idx_evm_sweep_items_session ON public.evm_sweep_items USING btree (session_id, status, id);

CREATE INDEX idx_evm_sweep_items_settled ON public.evm_sweep_items USING btree (blockchain_id, updated_at) WHERE ((status)::text = 'settled'::text);

CREATE INDEX idx_evm_sweep_items_verdicts ON public.evm_sweep_items USING btree (deposit_wallet_id, chain_asset_id, created_at) WHERE (((status)::text = 'settled'::text) OR (skip_reason_code IN ('zero_balance', 'below_threshold')));

CREATE INDEX idx_evm_sweep_items_wallet_asset ON public.evm_sweep_items USING btree (deposit_wallet_id, chain_asset_id, created_at);

CREATE INDEX idx_evm_sweep_leg_executions_claim ON public.evm_sweep_leg_executions USING btree (blockchain_id, status, lease_expires_at, created_at, id) WHERE ((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('signing'::character varying)::text]));

CREATE INDEX idx_evm_sweep_native_plans_observation ON public.evm_sweep_native_plans USING btree (balance_observation_id, planned_at DESC);

CREATE INDEX idx_evm_sweep_nonce_allocations_reconciliation ON public.evm_sweep_nonce_allocations USING btree (updated_at, id) WHERE ((status)::text = ANY (ARRAY[('reconciliation_required'::character varying)::text, ('operator_attention'::character varying)::text]));

CREATE INDEX idx_evm_sweep_reconciliation_attention ON public.evm_sweep_reconciliation_cases USING btree (attention_requested_at, id) WHERE ((status)::text = 'operator_attention'::text);

CREATE INDEX idx_evm_sweep_reconciliation_expired_lease ON public.evm_sweep_reconciliation_cases USING btree (lease_expires_at, id) WHERE ((status)::text = 'running'::text);

CREATE INDEX idx_evm_sweep_reconciliation_ready ON public.evm_sweep_reconciliation_cases USING btree (next_attempt_at, created_at, id) WHERE ((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('retry'::character varying)::text]));

CREATE INDEX idx_evm_sweep_sessions_claim ON public.evm_sweep_sessions USING btree (blockchain_id, status, lease_expires_at, created_at, id) WHERE ((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('planning'::character varying)::text]));

CREATE INDEX idx_evm_sweep_sessions_draining ON public.evm_sweep_sessions USING btree (blockchain_id, chain_asset_id, created_at) WHERE (((status)::text = 'planned'::text) AND (completed_at IS NULL));

CREATE INDEX idx_evm_sweep_sessions_status ON public.evm_sweep_sessions USING btree (status, blockchain_id, chain_asset_id);

DROP INDEX public.idx_lane_item_quarantine_cases;
CREATE INDEX idx_lane_item_quarantine_cases ON public.lane_item_quarantine USING btree (quarantined_at, id) WHERE (status = 'operator_attention'::text);

DROP INDEX public.idx_outbound_canonical_reorg_cases_open;
CREATE INDEX idx_outbound_canonical_reorg_cases_open ON public.outbound_canonical_reorg_cases USING btree (status, detected_at, id) WHERE ((status)::text <> 'resolved'::text);

CREATE INDEX idx_solana_sweep_transaction_intents_horizon ON public.solana_sweep_transaction_intents USING btree (blockchain_id, last_valid_block_height);

CREATE INDEX idx_tron_sweep_transaction_intents_expiration ON public.tron_sweep_transaction_intents USING btree (blockchain_id, expiration);

CREATE INDEX idx_xrpl_sweep_account_reserves_account ON public.xrpl_sweep_account_reserves USING btree (blockchain_id, account_address);

CREATE INDEX idx_xrpl_sweep_transaction_intents_window ON public.xrpl_sweep_transaction_intents USING btree (blockchain_id, last_ledger_sequence);

CREATE UNIQUE INDEX uq_evm_sweep_broadcast_attempts_initial ON public.evm_sweep_broadcast_attempts USING btree (signed_transaction_intent_id) WHERE (reconciliation_case_id IS NULL);

CREATE UNIQUE INDEX uq_evm_sweep_broadcast_attempts_reconciliation_fence ON public.evm_sweep_broadcast_attempts USING btree (reconciliation_case_id, reconciliation_fencing_token) WHERE (reconciliation_case_id IS NOT NULL);

CREATE UNIQUE INDEX uq_evm_sweep_canonical_reorg_case_current ON public.evm_sweep_canonical_reorg_cases USING btree (evm_sweep_leg_execution_id) WHERE ((status)::text <> 'resolved'::text);

CREATE UNIQUE INDEX uq_evm_sweep_items_active_lane ON public.evm_sweep_items USING btree (blockchain_id, chain_asset_id, source_address) WHERE ((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('reserved'::character varying)::text]));

CREATE UNIQUE INDEX uq_evm_sweep_nonce_allocations_one_nonterminal ON public.evm_sweep_nonce_allocations USING btree (nonce_state_id) WHERE ((status)::text = ANY (ARRAY[('allocated'::character varying)::text, ('signed'::character varying)::text, ('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text, ('operator_attention'::character varying)::text]));

CREATE UNIQUE INDEX uq_evm_sweep_sessions_active_asset ON public.evm_sweep_sessions USING btree (blockchain_id, chain_asset_id) WHERE (((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('planning'::character varying)::text])) AND (completed_at IS NULL));

CREATE TRIGGER evm_nonce_allocations_cross_family_guard BEFORE INSERT ON public.evm_nonce_allocations FOR EACH ROW EXECUTE FUNCTION public.guard_evm_outbound_nonce_family();

CREATE CONSTRAINT TRIGGER evm_sweep_allocations_broadcast_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_nonce_allocations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_broadcast_state_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_attempts_broadcast_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_broadcast_attempts DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_broadcast_state_consistency();

CREATE TRIGGER evm_sweep_balance_observations_chain_identity BEFORE INSERT ON public.evm_sweep_balance_observations FOR EACH ROW EXECUTE FUNCTION public.assert_sweep_chain_identity_pairing();

CREATE TRIGGER evm_sweep_balance_observations_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_balance_observations FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('EVM sweep balance observations are immutable');

CREATE TRIGGER evm_sweep_broadcast_attempts_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_broadcast_attempts FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_broadcast_attempt();

CREATE TRIGGER evm_sweep_broadcast_attempts_insert_guard BEFORE INSERT ON public.evm_sweep_broadcast_attempts FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_broadcast_attempt();

CREATE TRIGGER evm_sweep_canonical_reorg_account_fences_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_canonical_reorg_account_fences FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('EVM sweep canonical reorg account fences are append-only');

CREATE TRIGGER evm_sweep_canonical_reorg_account_fences_insert_guard BEFORE INSERT ON public.evm_sweep_canonical_reorg_account_fences FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_canonical_reorg_account_fence();

CREATE CONSTRAINT TRIGGER evm_sweep_canonical_reorg_cases_fence_guard AFTER INSERT OR UPDATE ON public.evm_sweep_canonical_reorg_cases DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_evm_sweep_canonical_reorg_case_fences();

CREATE TRIGGER evm_sweep_canonical_reorg_cases_identity_guard BEFORE DELETE OR UPDATE ON public.evm_sweep_canonical_reorg_cases FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_canonical_reorg_case();

CREATE TRIGGER evm_sweep_canonical_reorg_cases_insert_guard BEFORE INSERT ON public.evm_sweep_canonical_reorg_cases FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_canonical_reorg_case();

CREATE TRIGGER evm_sweep_erc20_balance_observations_chain_identity BEFORE INSERT ON public.evm_sweep_erc20_balance_observations FOR EACH ROW EXECUTE FUNCTION public.assert_sweep_chain_identity_pairing();

CREATE TRIGGER evm_sweep_erc20_balance_observations_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_erc20_balance_observations FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('EVM sweep ERC-20 balance observations are immutable');

CREATE TRIGGER evm_sweep_erc20_plan_legs_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_erc20_plan_legs FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('EVM sweep ERC-20 plan legs are immutable');

CREATE CONSTRAINT TRIGGER evm_sweep_erc20_plan_legs_reservation_consistency AFTER INSERT ON public.evm_sweep_erc20_plan_legs DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

CREATE TRIGGER evm_sweep_erc20_plans_chain_identity BEFORE INSERT ON public.evm_sweep_erc20_plans FOR EACH ROW EXECUTE FUNCTION public.assert_sweep_chain_identity_pairing();

CREATE TRIGGER evm_sweep_erc20_plans_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_erc20_plans FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('EVM sweep ERC-20 plans are immutable');

CREATE CONSTRAINT TRIGGER evm_sweep_erc20_plans_reservation_consistency AFTER INSERT ON public.evm_sweep_erc20_plans DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_executions_broadcast_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_leg_executions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_broadcast_state_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_fee_reservations_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_fee_reservations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_fee_reservations_execution_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_fee_reservations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_execution_parent_consistency();

CREATE TRIGGER evm_sweep_fee_reservations_insert_guard BEFORE INSERT ON public.evm_sweep_fee_reservations FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_fee_reservation();

CREATE TRIGGER evm_sweep_fee_reservations_lifecycle_guard BEFORE DELETE OR UPDATE ON public.evm_sweep_fee_reservations FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_fee_reservation();

CREATE TRIGGER evm_sweep_fee_settlements_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evm_sweep_fee_settlements FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_fee_settlement();

CREATE CONSTRAINT TRIGGER evm_sweep_intents_broadcast_consistency AFTER INSERT ON public.evm_sweep_signed_transaction_intents DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_broadcast_state_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_items_execution_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_items DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_execution_parent_consistency();

CREATE TRIGGER evm_sweep_items_pre_sign_lifecycle_guard BEFORE DELETE OR UPDATE ON public.evm_sweep_items FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle();

CREATE CONSTRAINT TRIGGER evm_sweep_items_reservation_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_items DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

CREATE TRIGGER evm_sweep_items_settle_changed_deposit_credits
    AFTER UPDATE OF status, skip_reason_code, created_at, deposit_wallet_id, chain_asset_id ON public.evm_sweep_items
    FOR EACH ROW
    WHEN ((OLD.status, OLD.skip_reason_code, OLD.created_at, OLD.deposit_wallet_id, OLD.chain_asset_id)
          IS DISTINCT FROM (NEW.status, NEW.skip_reason_code, NEW.created_at, NEW.deposit_wallet_id, NEW.chain_asset_id))
    EXECUTE FUNCTION public.settle_credits_of_changed_sweep_item();

CREATE TRIGGER evm_sweep_items_settle_deposit_credits AFTER INSERT ON public.evm_sweep_items FOR EACH ROW EXECUTE FUNCTION public.settle_credits_of_changed_sweep_item();

CREATE TRIGGER evm_sweep_leg_executions_insert_guard BEFORE INSERT ON public.evm_sweep_leg_executions FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_leg_execution();

CREATE TRIGGER evm_sweep_leg_executions_lifecycle_guard BEFORE DELETE OR UPDATE ON public.evm_sweep_leg_executions FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_leg_execution();

CREATE CONSTRAINT TRIGGER evm_sweep_leg_executions_parent_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_leg_executions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_execution_parent_consistency();

CREATE TRIGGER evm_sweep_leg_executions_recovery_hold BEFORE UPDATE ON public.evm_sweep_leg_executions FOR EACH ROW EXECUTE FUNCTION public.hold_new_work_during_recovery();

CREATE TRIGGER evm_sweep_leg_executions_settle_changed_deposit_credits AFTER UPDATE OF attention_reason_code ON public.evm_sweep_leg_executions FOR EACH ROW WHEN ((((old.attention_reason_code)::text = 'protocol_execution_failed'::text) IS DISTINCT FROM ((new.attention_reason_code)::text = 'protocol_execution_failed'::text))) EXECUTE FUNCTION public.settle_credits_of_changed_sweep_leg();

CREATE TRIGGER evm_sweep_leg_executions_settle_deposit_credits AFTER INSERT ON public.evm_sweep_leg_executions FOR EACH ROW WHEN (((new.attention_reason_code)::text = 'protocol_execution_failed'::text)) EXECUTE FUNCTION public.settle_credits_of_changed_sweep_leg();

CREATE TRIGGER evm_sweep_native_plans_chain_identity BEFORE INSERT ON public.evm_sweep_native_plans FOR EACH ROW EXECUTE FUNCTION public.assert_sweep_chain_identity_pairing();

CREATE TRIGGER evm_sweep_native_plans_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_native_plans FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('EVM sweep native plans are immutable');

CREATE CONSTRAINT TRIGGER evm_sweep_native_plans_reservation_consistency AFTER INSERT ON public.evm_sweep_native_plans DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

CREATE TRIGGER evm_sweep_native_plans_xrpl_reserve BEFORE INSERT ON public.evm_sweep_native_plans FOR EACH ROW EXECUTE FUNCTION public.enforce_xrpl_sweep_native_plan_reserve();

CREATE TRIGGER evm_sweep_nonce_allocations_allocator BEFORE INSERT ON public.evm_sweep_nonce_allocations FOR EACH ROW EXECUTE FUNCTION public.allocate_evm_sweep_account_nonce();

CREATE TRIGGER evm_sweep_nonce_allocations_cross_family_guard BEFORE INSERT ON public.evm_sweep_nonce_allocations FOR EACH ROW EXECUTE FUNCTION public.guard_evm_outbound_nonce_family();

CREATE TRIGGER evm_sweep_nonce_allocations_identity_guard BEFORE DELETE OR UPDATE ON public.evm_sweep_nonce_allocations FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_nonce_allocation();

CREATE CONSTRAINT TRIGGER evm_sweep_reconciliation_broadcast_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_reconciliation_cases DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_broadcast_state_consistency();

CREATE TRIGGER evm_sweep_reconciliation_cases_insert_guard BEFORE INSERT ON public.evm_sweep_reconciliation_cases FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_reconciliation_case();

CREATE TRIGGER evm_sweep_reconciliation_lifecycle_guard BEFORE DELETE OR UPDATE ON public.evm_sweep_reconciliation_cases FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_reconciliation_case();

CREATE TRIGGER evm_sweep_sessions_console_notify AFTER INSERT ON public.evm_sweep_sessions FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER evm_sweep_sessions_console_notify_update
    AFTER UPDATE OF status, failure_code, completed_at ON public.evm_sweep_sessions
    FOR EACH ROW
    WHEN ((OLD.status, OLD.failure_code, OLD.completed_at)
          IS DISTINCT FROM (NEW.status, NEW.failure_code, NEW.completed_at))
    EXECUTE FUNCTION public.notify_console_change();

CREATE CONSTRAINT TRIGGER evm_sweep_sessions_execution_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_sessions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_execution_parent_consistency();

CREATE TRIGGER evm_sweep_sessions_pre_sign_lifecycle_guard BEFORE DELETE OR UPDATE ON public.evm_sweep_sessions FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_session_pre_sign_lifecycle();

CREATE CONSTRAINT TRIGGER evm_sweep_sessions_reservation_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_sessions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

CREATE TRIGGER evm_sweep_signed_intents_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_signed_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('signed EVM sweep transaction identity and bytes are immutable');

CREATE TRIGGER evm_sweep_signed_intents_insert_guard BEFORE INSERT ON public.evm_sweep_signed_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_signed_intent();

CREATE TRIGGER evm_sweep_signed_transaction_intents_queue_landings AFTER INSERT ON public.evm_sweep_signed_transaction_intents REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.queue_landings_of_sweep_intents();

CREATE TRIGGER evm_sweep_transaction_links_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_transaction_links FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('EVM sweep transaction links are immutable');

CREATE TRIGGER evm_sweep_transaction_links_insert_guard BEFORE INSERT ON public.evm_sweep_transaction_links FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_transaction_link();

CREATE TRIGGER evm_sweep_transaction_links_queue_late_work AFTER INSERT ON public.evm_sweep_transaction_links REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_transactions();

CREATE TRIGGER evm_sweep_transaction_links_settle_landings AFTER INSERT ON public.evm_sweep_transaction_links REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.settle_landings_of_links();

CREATE TRIGGER solana_sweep_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.solana_sweep_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('Solana sweep transaction intents are immutable');

CREATE TRIGGER solana_sweep_transaction_intents_validate BEFORE INSERT ON public.solana_sweep_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_solana_sweep_transaction_intent();

CREATE TRIGGER tron_sweep_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.tron_sweep_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('Tron sweep transaction intents are immutable');

CREATE TRIGGER tron_sweep_transaction_intents_validate BEFORE INSERT ON public.tron_sweep_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_tron_sweep_transaction_intent();

CREATE TRIGGER xrpl_sweep_account_reserves_immutable BEFORE DELETE OR UPDATE ON public.xrpl_sweep_account_reserves FOR EACH ROW EXECUTE FUNCTION public.reject_xrpl_sweep_account_reserve_mutation();

CREATE TRIGGER xrpl_sweep_account_reserves_validate BEFORE INSERT ON public.xrpl_sweep_account_reserves FOR EACH ROW EXECUTE FUNCTION public.validate_new_xrpl_sweep_account_reserve();

CREATE TRIGGER xrpl_sweep_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.xrpl_sweep_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('XRPL sweep transaction intents are immutable');

CREATE TRIGGER xrpl_sweep_transaction_intents_validate BEFORE INSERT ON public.xrpl_sweep_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_xrpl_sweep_transaction_intent();

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT evm_sweep_canonical_reorg_cases_audit_event_id_fkey FOREIGN KEY (audit_event_id) REFERENCES public.audit_events(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT evm_sweep_canonical_reorg_cases_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT evm_sweep_canonical_reorg_cases_reinclusion_fee_posting_id_fkey FOREIGN KEY (reinclusion_fee_posting_id) REFERENCES public.project_asset_postings(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT evm_sweep_canonical_reorg_cases_superseded_audit_event_id_fkey FOREIGN KEY (superseded_audit_event_id) REFERENCES public.audit_events(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_balance_observations
    ADD CONSTRAINT fk_evm_sweep_balance_observations_block FOREIGN KEY (block_id, blockchain_id) REFERENCES public.chain_blocks(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_balance_observations
    ADD CONSTRAINT fk_evm_sweep_balance_observations_checkpoint FOREIGN KEY (checkpoint_id, blockchain_id) REFERENCES public.chain_sync_checkpoints(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_balance_observations
    ADD CONSTRAINT fk_evm_sweep_balance_observations_item FOREIGN KEY (evm_sweep_item_id, blockchain_id) REFERENCES public.evm_sweep_items(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_balance_observations
    ADD CONSTRAINT fk_evm_sweep_balance_observations_policy FOREIGN KEY (confirmation_policy_id, confirmation_policy_version, blockchain_id) REFERENCES public.confirmation_policies(id, version, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_broadcast_attempts
    ADD CONSTRAINT fk_evm_sweep_broadcast_attempts_intent FOREIGN KEY (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_signed_transaction_intents(id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_broadcast_attempts
    ADD CONSTRAINT fk_evm_sweep_broadcast_attempts_reconciliation FOREIGN KEY (reconciliation_case_id, signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_reconciliation_cases(id, signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_account_fences
    ADD CONSTRAINT fk_evm_sweep_canonical_reorg_account_fence_account FOREIGN KEY (project_asset_account_id, blockchain_id, chain_asset_id) REFERENCES public.project_asset_accounts(id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_account_fences
    ADD CONSTRAINT fk_evm_sweep_canonical_reorg_account_fence_case FOREIGN KEY (case_id, blockchain_id) REFERENCES public.evm_sweep_canonical_reorg_cases(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT fk_evm_sweep_canonical_reorg_case_execution FOREIGN KEY (evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_leg_executions(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT fk_evm_sweep_canonical_reorg_case_former_block FOREIGN KEY (former_inclusion_block_id, blockchain_id) REFERENCES public.chain_blocks(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT fk_evm_sweep_canonical_reorg_case_intent FOREIGN KEY (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_signed_transaction_intents(id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT fk_evm_sweep_canonical_reorg_case_transaction FOREIGN KEY (chain_transaction_id, blockchain_id) REFERENCES public.chain_transactions(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT fk_evm_sweep_erc20_observations_block FOREIGN KEY (block_id, blockchain_id) REFERENCES public.chain_blocks(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT fk_evm_sweep_erc20_observations_checkpoint FOREIGN KEY (checkpoint_id, blockchain_id) REFERENCES public.chain_sync_checkpoints(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT fk_evm_sweep_erc20_observations_item FOREIGN KEY (evm_sweep_item_id, blockchain_id, token_chain_asset_id) REFERENCES public.evm_sweep_items(id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT fk_evm_sweep_erc20_observations_native_asset FOREIGN KEY (native_chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT fk_evm_sweep_erc20_observations_policy FOREIGN KEY (confirmation_policy_id, confirmation_policy_version, blockchain_id) REFERENCES public.confirmation_policies(id, version, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT fk_evm_sweep_erc20_observations_token_asset FOREIGN KEY (token_chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT fk_evm_sweep_erc20_plan_legs_dependency FOREIGN KEY (depends_on_leg_id, erc20_plan_id) REFERENCES public.evm_sweep_erc20_plan_legs(id, erc20_plan_id) ON DELETE RESTRICT DEFERRABLE;

ALTER TABLE ONLY public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT fk_evm_sweep_erc20_plan_legs_plan FOREIGN KEY (erc20_plan_id, blockchain_id) REFERENCES public.evm_sweep_erc20_plans(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT fk_evm_sweep_erc20_plans_item FOREIGN KEY (evm_sweep_item_id, blockchain_id, token_chain_asset_id) REFERENCES public.evm_sweep_items(id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT fk_evm_sweep_erc20_plans_native_asset FOREIGN KEY (native_chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT fk_evm_sweep_erc20_plans_observation FOREIGN KEY (erc20_balance_observation_id, evm_sweep_item_id, blockchain_id) REFERENCES public.evm_sweep_erc20_balance_observations(id, evm_sweep_item_id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT fk_evm_sweep_erc20_plans_token_asset FOREIGN KEY (token_chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT fk_evm_sweep_fee_reservations_account FOREIGN KEY (project_asset_account_id, blockchain_id, native_chain_asset_id) REFERENCES public.project_asset_accounts(id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT fk_evm_sweep_fee_reservations_erc20_plan FOREIGN KEY (erc20_plan_id) REFERENCES public.evm_sweep_erc20_plans(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT fk_evm_sweep_fee_reservations_item FOREIGN KEY (evm_sweep_item_id, blockchain_id) REFERENCES public.evm_sweep_items(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT fk_evm_sweep_fee_reservations_native_asset FOREIGN KEY (native_chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT fk_evm_sweep_fee_reservations_native_plan FOREIGN KEY (native_plan_id) REFERENCES public.evm_sweep_native_plans(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT fk_evm_sweep_fee_reservations_settlement FOREIGN KEY (settlement_posting_id) REFERENCES public.project_asset_postings(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_fee_settlements
    ADD CONSTRAINT fk_evm_sweep_fee_settlements_execution FOREIGN KEY (evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_leg_executions(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_fee_settlements
    ADD CONSTRAINT fk_evm_sweep_fee_settlements_posting FOREIGN KEY (project_asset_posting_id) REFERENCES public.project_asset_postings(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_fee_settlements
    ADD CONSTRAINT fk_evm_sweep_fee_settlements_reservation FOREIGN KEY (fee_reservation_id) REFERENCES public.evm_sweep_fee_reservations(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_items
    ADD CONSTRAINT fk_evm_sweep_items_session FOREIGN KEY (session_id, blockchain_id, chain_asset_id) REFERENCES public.evm_sweep_sessions(id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_items
    ADD CONSTRAINT fk_evm_sweep_items_wallet FOREIGN KEY (deposit_wallet_id, blockchain_id) REFERENCES public.deposit_wallets(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT fk_evm_sweep_leg_executions_erc20_leg FOREIGN KEY (erc20_plan_leg_id, erc20_plan_id, blockchain_id, leg_ordinal, kind, source_address) REFERENCES public.evm_sweep_erc20_plan_legs(id, erc20_plan_id, blockchain_id, ordinal, kind, from_address) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT fk_evm_sweep_leg_executions_erc20_plan FOREIGN KEY (erc20_plan_id, evm_sweep_item_id, blockchain_id, chain_asset_id, plan_generation) REFERENCES public.evm_sweep_erc20_plans(id, evm_sweep_item_id, blockchain_id, token_chain_asset_id, plan_generation) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT fk_evm_sweep_leg_executions_fee FOREIGN KEY (fee_reservation_id, evm_sweep_item_id, blockchain_id) REFERENCES public.evm_sweep_fee_reservations(id, evm_sweep_item_id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT fk_evm_sweep_leg_executions_item FOREIGN KEY (evm_sweep_item_id, session_id, blockchain_id, chain_asset_id) REFERENCES public.evm_sweep_items(id, session_id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT fk_evm_sweep_leg_executions_native_plan FOREIGN KEY (native_plan_id, evm_sweep_item_id, blockchain_id, chain_asset_id, plan_generation, source_address, destination_address) REFERENCES public.evm_sweep_native_plans(id, evm_sweep_item_id, blockchain_id, chain_asset_id, plan_generation, source_address, destination_address) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_native_plans
    ADD CONSTRAINT fk_evm_sweep_native_plans_item FOREIGN KEY (evm_sweep_item_id, blockchain_id, chain_asset_id) REFERENCES public.evm_sweep_items(id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_native_plans
    ADD CONSTRAINT fk_evm_sweep_native_plans_observation FOREIGN KEY (balance_observation_id, evm_sweep_item_id, blockchain_id) REFERENCES public.evm_sweep_balance_observations(id, evm_sweep_item_id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_nonce_allocations
    ADD CONSTRAINT fk_evm_sweep_nonce_allocations_execution FOREIGN KEY (evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_leg_executions(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_nonce_allocations
    ADD CONSTRAINT fk_evm_sweep_nonce_allocations_state FOREIGN KEY (nonce_state_id, blockchain_id, address) REFERENCES public.evm_account_nonce_states(id, blockchain_id, address) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT fk_evm_sweep_reconciliation_attempt FOREIGN KEY (broadcast_attempt_id, signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_broadcast_attempts(id, signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT fk_evm_sweep_reconciliation_execution FOREIGN KEY (evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_leg_executions(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT fk_evm_sweep_reconciliation_intent FOREIGN KEY (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_signed_transaction_intents(id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_sessions
    ADD CONSTRAINT fk_evm_sweep_sessions_asset FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT fk_evm_sweep_signed_intents_allocation FOREIGN KEY (evm_sweep_nonce_allocation_id, evm_sweep_leg_execution_id, blockchain_id, signing_generation) REFERENCES public.evm_sweep_nonce_allocations(id, evm_sweep_leg_execution_id, blockchain_id, generation) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT fk_evm_sweep_signed_intents_execution FOREIGN KEY (evm_sweep_leg_execution_id, evm_sweep_item_id, blockchain_id) REFERENCES public.evm_sweep_leg_executions(id, evm_sweep_item_id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_transaction_links
    ADD CONSTRAINT fk_evm_sweep_transaction_links_execution FOREIGN KEY (evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_leg_executions(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_transaction_links
    ADD CONSTRAINT fk_evm_sweep_transaction_links_intent FOREIGN KEY (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_signed_transaction_intents(id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evm_sweep_transaction_links
    ADD CONSTRAINT fk_evm_sweep_transaction_links_transaction FOREIGN KEY (chain_transaction_id, blockchain_id) REFERENCES public.chain_transactions(id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.outbound_canonical_reorg_cases
    ADD CONSTRAINT fk_outbound_canonical_reorg_case_nonce FOREIGN KEY (evm_nonce_allocation_id, withdrawal_id, blockchain_id) REFERENCES public.evm_nonce_allocations(id, withdrawal_id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.solana_sweep_transaction_intents
    ADD CONSTRAINT fk_solana_sweep_transaction_intents_intent FOREIGN KEY (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_signed_transaction_intents(id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.tron_sweep_transaction_intents
    ADD CONSTRAINT fk_tron_sweep_transaction_intents_intent FOREIGN KEY (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_signed_transaction_intents(id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.xrpl_sweep_account_reserves
    ADD CONSTRAINT fk_xrpl_sweep_account_reserves_observation FOREIGN KEY (balance_observation_id, evm_sweep_item_id, blockchain_id) REFERENCES public.evm_sweep_balance_observations(id, evm_sweep_item_id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.xrpl_sweep_transaction_intents
    ADD CONSTRAINT fk_xrpl_sweep_transaction_intents_intent FOREIGN KEY (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_signed_transaction_intents(id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.outbound_canonical_reorg_cases
    ADD CONSTRAINT outbound_canonical_reorg_cases_superseded_audit_event_id_fkey FOREIGN KEY (superseded_audit_event_id) REFERENCES public.audit_events(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.solana_sweep_transaction_intents
    ADD CONSTRAINT solana_sweep_transaction_intents_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.sweep_verdicts
    ADD CONSTRAINT sweep_verdicts_withdrawal_id_fkey FOREIGN KEY (withdrawal_id) REFERENCES public.withdrawals(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.tron_sweep_transaction_intents
    ADD CONSTRAINT tron_sweep_transaction_intents_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.xrpl_sweep_account_reserves
    ADD CONSTRAINT xrpl_sweep_account_reserves_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.xrpl_sweep_transaction_intents
    ADD CONSTRAINT xrpl_sweep_transaction_intents_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

REVOKE ALL ON FUNCTION public.allocate_evm_sweep_account_nonce() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.assert_evm_sweep_broadcast_state_consistency(checked_execution_id uuid) FROM PUBLIC;

REVOKE ALL ON FUNCTION public.assert_evm_sweep_execution_parent_consistency(checked_session_id uuid) FROM PUBLIC;

REVOKE ALL ON FUNCTION public.assert_evm_sweep_item_execution_parent_consistency(checked_session_id uuid, checked_item_id uuid) FROM PUBLIC;

REVOKE ALL ON FUNCTION public.assert_evm_sweep_item_reservation_consistency(checked_session_id uuid, checked_item_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.assert_evm_sweep_item_reservation_consistency(checked_session_id uuid, checked_item_id uuid) TO fiatless_runtime;

REVOKE ALL ON FUNCTION public.assert_evm_sweep_reservation_consistency(checked_session_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.assert_evm_sweep_reservation_consistency(checked_session_id uuid) TO fiatless_runtime;

REVOKE ALL ON FUNCTION public.assert_sweep_chain_identity_pairing() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.check_evm_sweep_broadcast_state_consistency() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.check_evm_sweep_execution_parent_consistency() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.check_evm_sweep_reservation_consistency() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.enforce_xrpl_sweep_native_plan_reserve() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.evm_nonce_consumed_elsewhere(checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.evm_nonce_consumed_elsewhere(checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text) TO fiatless_runtime;

REVOKE ALL ON FUNCTION public.guard_evm_outbound_nonce_family() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.protect_evm_sweep_broadcast_attempt() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.protect_evm_sweep_canonical_reorg_case() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.protect_evm_sweep_fee_reservation() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.protect_evm_sweep_fee_settlement() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.protect_evm_sweep_leg_execution() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.protect_evm_sweep_nonce_allocation() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.protect_evm_sweep_reconciliation_case() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.protect_evm_sweep_session_pre_sign_lifecycle() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.queue_landings_of_sweep_intents() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.reject_xrpl_sweep_account_reserve_mutation() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.settle_credits_of_changed_sweep_item() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.settle_credits_of_changed_sweep_leg() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.sweep_item_handles_credits(item_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.sweep_item_handles_credits(item_id uuid) TO fiatless_runtime;

REVOKE ALL ON FUNCTION public.tron_sweep_expiration_has_passed(checked_intent_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.tron_sweep_expiration_has_passed(checked_intent_id uuid) TO fiatless_runtime;

REVOKE ALL ON FUNCTION public.validate_evm_sweep_canonical_reorg_case_fences() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.validate_new_evm_sweep_broadcast_attempt() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.validate_new_evm_sweep_canonical_reorg_account_fence() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.validate_new_evm_sweep_canonical_reorg_case() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.validate_new_evm_sweep_fee_reservation() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.validate_new_evm_sweep_leg_execution() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.validate_new_evm_sweep_reconciliation_case() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.validate_new_evm_sweep_signed_intent() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.validate_new_evm_sweep_transaction_link() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.validate_new_solana_sweep_transaction_intent() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.validate_new_tron_sweep_transaction_intent() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.validate_new_xrpl_sweep_account_reserve() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.validate_new_xrpl_sweep_transaction_intent() FROM PUBLIC;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_fee_reservations TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_leg_executions TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_native_plans TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_nonce_allocations TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_transaction_links TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_balance_observations TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_canonical_reorg_account_fences TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_canonical_reorg_cases TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_erc20_plans TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_fee_settlements TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_items TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_runtime;
GRANT SELECT ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_admin;

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_sessions TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.solana_sweep_transaction_intents TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.tron_sweep_transaction_intents TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.xrpl_sweep_account_reserves TO fiatless_runtime;

GRANT SELECT,INSERT,UPDATE ON TABLE public.xrpl_sweep_transaction_intents TO fiatless_runtime;

COMMIT;
