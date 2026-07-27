BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 28 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Migration 28 — canonical settlement surface for EVM sweeps.
--
-- This migration adds storage and guards only. It composes no worker, exposes
-- no send command, and does not extend confirmation ownership: with no Go
-- owner the settled state is unreachable, exactly like migrations 18-27.
--
-- It closes the three structural gaps that make settlement expressible:
--   (a) a sweep leg has no terminal settled state,
--   (b) a sweep fee hold has no consumed transition and no posting link, and
--   (c) there is no durable link from a leg to the canonical transaction that
--       settled it.
--
-- The accounting itself stays out of this migration. Sweep principal is an
-- internal custody movement between two project-owned addresses and nets to
-- zero; only the actual native network fee leaves the project, and it debits
-- exactly once against the hold consumed here.

-- ---------------------------------------------------------------------------
-- (a) The durable link from one sweep leg to the canonical transaction.
-- ---------------------------------------------------------------------------
CREATE TABLE public.evm_sweep_transaction_links (
    id UUID PRIMARY KEY,
    evm_sweep_leg_execution_id UUID NOT NULL,
    signed_transaction_intent_id UUID NOT NULL,
    chain_transaction_id UUID NOT NULL,
    project_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    tx_hash TEXT NOT NULL CHECK (tx_hash ~ '^0x[0-9a-f]{64}$'),
    source_address TEXT NOT NULL CHECK (
        source_address ~ '^0x[0-9a-f]{40}$' AND
        source_address <> '0x0000000000000000000000000000000000000000'
    ),
    destination_address TEXT NOT NULL CHECK (
        destination_address ~ '^0x[0-9a-f]{40}$' AND
        destination_address <> '0x0000000000000000000000000000000000000000' AND
        destination_address <> source_address
    ),
    linked_by VARCHAR(255) NOT NULL CHECK (btrim(linked_by) <> ''),
    linked_at TIMESTAMPTZ(6) NOT NULL,
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    -- One leg settles through exactly one canonical transaction, and one
    -- canonical transaction settles exactly one leg.
    CONSTRAINT uq_evm_sweep_transaction_links_execution
        UNIQUE (evm_sweep_leg_execution_id),
    CONSTRAINT uq_evm_sweep_transaction_links_intent
        UNIQUE (signed_transaction_intent_id),
    CONSTRAINT uq_evm_sweep_transaction_links_transaction
        UNIQUE (chain_transaction_id, blockchain_id),
    CONSTRAINT fk_evm_sweep_transaction_links_execution
        FOREIGN KEY (evm_sweep_leg_execution_id, project_id, blockchain_id)
        REFERENCES public.evm_sweep_leg_executions(id, project_id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_transaction_links_intent
        FOREIGN KEY (
            signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id
        )
        REFERENCES public.evm_sweep_signed_transaction_intents(
            id, evm_sweep_leg_execution_id, blockchain_id
        )
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_transaction_links_transaction
        FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES public.chain_transactions(id, blockchain_id)
        ON DELETE RESTRICT,
    CHECK (linked_at >= created_at - INTERVAL '10 minutes')
);

CREATE INDEX idx_evm_sweep_transaction_links_transaction
    ON public.evm_sweep_transaction_links(chain_transaction_id);

-- The link is settlement provenance: it is written once and never edited.
CREATE FUNCTION public.reject_evm_sweep_transaction_link_mutation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep transaction links are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER evm_sweep_transaction_links_immutable
BEFORE UPDATE OR DELETE ON public.evm_sweep_transaction_links
FOR EACH ROW
EXECUTE FUNCTION public.reject_evm_sweep_transaction_link_mutation();

-- The link must describe the exact immutable signed transaction it settles.
CREATE FUNCTION public.validate_new_evm_sweep_transaction_link()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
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
       AND execution.project_id = NEW.project_id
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

CREATE TRIGGER evm_sweep_transaction_links_insert_guard
BEFORE INSERT ON public.evm_sweep_transaction_links
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_evm_sweep_transaction_link();

-- ---------------------------------------------------------------------------
-- (b) A sweep fee hold may now be consumed against an exact fee posting.
-- ---------------------------------------------------------------------------
ALTER TABLE public.evm_sweep_fee_reservations
    ADD COLUMN settlement_posting_id UUID,
    DROP CONSTRAINT evm_sweep_fee_reservations_status_check,
    DROP CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle,
    ADD CONSTRAINT ck_evm_sweep_fee_reservations_status
        CHECK (status IN ('active','released','consumed')),
    ADD CONSTRAINT uq_evm_sweep_fee_reservations_settlement
        UNIQUE (settlement_posting_id),
    ADD CONSTRAINT fk_evm_sweep_fee_reservations_settlement
        FOREIGN KEY (settlement_posting_id)
        REFERENCES public.project_asset_postings(id)
        ON DELETE RESTRICT,
    ADD CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle CHECK (
        (
            status = 'active' AND
            release_reason_code IS NULL AND released_by IS NULL AND
            terminal_at IS NULL AND settlement_posting_id IS NULL
        ) OR (
            status = 'released' AND
            release_reason_code = 'session_cancelled' AND
            released_by IS NOT NULL AND btrim(released_by) <> '' AND
            terminal_at IS NOT NULL AND updated_at >= terminal_at AND
            settlement_posting_id IS NULL
        ) OR (
            status = 'consumed' AND
            release_reason_code IS NULL AND released_by IS NULL AND
            terminal_at IS NOT NULL AND updated_at >= terminal_at AND
            settlement_posting_id IS NOT NULL
        )
    );

-- Adds the active -> consumed transition. The consuming posting must be a
-- native-fee debit on this hold's own account for no more than the reserved
-- maximum, so an actual fee can never exceed the amount that was held.
CREATE OR REPLACE FUNCTION public.protect_evm_sweep_fee_reservation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    locked_account UUID;
    posting_direction TEXT;
    posting_account UUID;
    posting_asset UUID;
    posting_role TEXT;
    posting_amount NUMERIC;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep fee reservations cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_item_id IS DISTINCT FROM OLD.evm_sweep_item_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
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
            NEW.release_reason_code = 'session_cancelled' AND
            NEW.released_by IS NOT NULL AND btrim(NEW.released_by) <> '' AND
            NEW.terminal_at IS NOT NULL
        ) OR (
            OLD.status = 'active' AND NEW.status = 'consumed' AND
            NEW.settlement_posting_id IS NOT NULL AND
            NEW.terminal_at IS NOT NULL
        )
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep fee reservation transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status = 'consumed' THEN
        SELECT posting.direction, posting.project_asset_account_id,
               posting.chain_asset_id, posting.role, posting.amount
          INTO posting_direction, posting_account, posting_asset,
               posting_role, posting_amount
          FROM public.project_asset_postings AS posting
         WHERE posting.id = NEW.settlement_posting_id;
        IF NOT FOUND OR
           posting_direction <> 'debit' OR
           posting_role <> 'network_fee' OR
           posting_account IS DISTINCT FROM NEW.project_asset_account_id OR
           posting_asset IS DISTINCT FROM NEW.native_chain_asset_id OR
           posting_amount > NEW.amount THEN
            RAISE EXCEPTION 'consumed EVM sweep fee reservation requires an exact native-fee debit within its reserved maximum'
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

-- ---------------------------------------------------------------------------
-- (c) A sweep leg execution gains its terminal settled state.
-- ---------------------------------------------------------------------------
ALTER TABLE public.evm_sweep_leg_executions
    DROP CONSTRAINT evm_sweep_leg_executions_status_check,
    ADD CONSTRAINT ck_evm_sweep_leg_executions_status CHECK (status IN (
        'queued','signing','broadcast','reconciliation_required',
        'settled','failed','operator_attention','cancelled'
    ));

-- Replaces migration 27's guard, adding only broadcast -> settled and making
-- settled terminal. Every other rule is carried over unchanged.
CREATE OR REPLACE FUNCTION public.protect_evm_sweep_leg_execution()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    has_nonce_allocation BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep leg executions cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_item_id IS DISTINCT FROM OLD.evm_sweep_item_id OR
       NEW.session_id IS DISTINCT FROM OLD.session_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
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
    IF OLD.status IN ('settled','failed','operator_attention','cancelled') AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep leg executions are immutable'
            USING ERRCODE = '55000';
    END IF;
    SELECT EXISTS (
        SELECT 1
          FROM public.evm_sweep_nonce_allocations AS allocation
         WHERE allocation.evm_sweep_leg_execution_id = OLD.id
    ) INTO has_nonce_allocation;
    IF has_nonce_allocation AND OLD.status = 'signing' AND (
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
        RAISE EXCEPTION 'nonce-bearing EVM sweep execution cannot be reclaimed, failed, or cancelled'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND
         NEW.status IN ('signing','failed','cancelled')) OR
        (OLD.status = 'signing' AND
         NEW.status IN (
             'broadcast','reconciliation_required','failed',
             'operator_attention','cancelled'
         )) OR
        (OLD.status = 'broadcast' AND
         NEW.status IN ('settled','reconciliation_required','operator_attention')) OR
        (OLD.status = 'reconciliation_required' AND
         NEW.status IN ('broadcast','operator_attention'))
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
            ELSIF NOT has_nonce_allocation AND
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

-- ---------------------------------------------------------------------------
-- (d) Both commit-time consistency barriers learn the settled shape.
-- ---------------------------------------------------------------------------

-- A settled execution pairs with a confirmed nonce allocation, carries its
-- canonical transaction link, retains no started attempt, and proves the
-- transaction reached the chain either by an accepted attempt or by a resolved
-- reconciliation that observed the exact transaction.
CREATE OR REPLACE FUNCTION public.assert_evm_sweep_broadcast_state_consistency(
    checked_execution_id UUID
)
RETURNS void
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    execution_status TEXT;
    intent_id UUID;
    allocation_status TEXT;
    initial_attempt_status TEXT;
    case_id UUID;
    case_status TEXT;
    case_fence BIGINT;
    case_resolution_code TEXT;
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
     WHERE signed_transaction_intent_id = intent_id;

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
    ELSIF execution_status = 'settled' AND allocation_status = 'confirmed' THEN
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
    ELSE
        RAISE EXCEPTION 'EVM sweep execution, nonce allocation, attempt, and reconciliation states are split'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

-- A settled execution keeps its planned session and reserved item, but its fee
-- hold has moved from active to consumed. Every other pairing is unchanged.
CREATE OR REPLACE FUNCTION public.assert_evm_sweep_execution_parent_consistency(
    checked_session_id UUID
)
RETURNS void
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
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
                   execution.status = 'settled' AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status = 'consumed'
                   )
               ) OR (
                   execution.status NOT IN ('cancelled','settled') AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status = 'active'
                   )
               ) OR (
                   execution.status = 'failed' AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                   )
               ) OR (
                   execution.status <> 'settled' AND
                   (session.status <> 'planned' OR
                    item.status <> 'reserved' OR
                    reservation.status <> 'active') AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                   )
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep execution, parent, and fee-hold lifecycle must change atomically before signing'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

-- A settled leg keeps its reserved item while its hold moves to consumed, so
-- the item<->hold pairing and lifecycle arms must accept a consumed hold. The
-- cancelled-session arm still demands no active hold and is unchanged.
CREATE OR REPLACE FUNCTION public.assert_evm_sweep_reservation_consistency(
    checked_session_id UUID
)
RETURNS void
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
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
           AND (item.status = 'reserved') IS DISTINCT FROM EXISTS (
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
               (reservation.status IN ('active','consumed') AND (
                    item.status <> 'reserved' OR session_status <> 'planned'
               )) OR
               (reservation.status = 'released' AND (
                    item.status <> 'cancelled' OR session_status <> 'cancelled' OR
                    reservation.release_reason_code <> 'session_cancelled' OR
                    reservation.released_by IS DISTINCT FROM session_cancelled_by OR
                    reservation.terminal_at > session_cancelled_at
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
        RAISE EXCEPTION 'EVM sweep fee reservation no longer matches its exact greatest plan'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

-- ---------------------------------------------------------------------------
-- (e) Grants. The settlement writer may link and consume, nothing more.
-- ---------------------------------------------------------------------------
GRANT SELECT ON public.evm_sweep_transaction_links TO fiatless_sweep_writer;
GRANT SELECT ON public.evm_sweep_transaction_links TO fiatless_runtime;
GRANT INSERT (
    id, evm_sweep_leg_execution_id, signed_transaction_intent_id,
    chain_transaction_id, project_id, blockchain_id, tx_hash,
    source_address, destination_address, linked_by, linked_at, created_at
) ON public.evm_sweep_transaction_links TO fiatless_sweep_writer;

GRANT UPDATE (settlement_posting_id)
    ON public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

COMMIT;
