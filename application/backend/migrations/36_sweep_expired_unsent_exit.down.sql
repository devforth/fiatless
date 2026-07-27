BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 36 down must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_fee_reservations IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_leg_executions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_nonce_allocations IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_signed_transaction_intents IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_broadcast_attempts IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_transaction_links IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_canonical_reorg_cases IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.tron_sweep_transaction_intents IN ACCESS EXCLUSIVE MODE;

-- The downgrade refuses rather than discards. Every refusal is UNSCOPED -- no
-- `runtime.namespace = 'eip155'` filter -- because a scoped guard becomes a
-- no-op the moment a second chain shares these tables, reporting success while
-- dropping constraints out from under live non-EVM rows.
DO $$
DECLARE
    target RECORD;
    offending BIGINT;
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.evm_sweep_leg_executions
         WHERE status = 'expired_unsent'
    ) OR EXISTS (
        SELECT 1 FROM public.evm_sweep_nonce_allocations
         WHERE status = 'expired_unsent'
    ) THEN
        RAISE EXCEPTION 'refusing to downgrade: sweep executions terminalized as expired_unsent exist'
            USING ERRCODE = '55000';
    END IF;

    -- A hold released for expiry is money already returned to the project. The
    -- restored CHECK would reject the row, so refusing here names the real
    -- reason instead of surfacing a constraint-validation trace.
    IF EXISTS (
        SELECT 1 FROM public.evm_sweep_fee_reservations
         WHERE release_reason_code = 'expired_without_inclusion'
    ) THEN
        RAISE EXCEPTION 'refusing to downgrade: sweep fee holds released for expiry exist'
            USING ERRCODE = '55000';
    END IF;

    IF EXISTS (SELECT 1 FROM public.tron_sweep_transaction_intents) THEN
        RAISE EXCEPTION 'refusing to downgrade: Tron sweep signing evidence exists'
            USING ERRCODE = '55000';
    END IF;

    FOR target IN
        SELECT *
          FROM (VALUES
              ('evm_sweep_leg_executions', 'source_address'),
              ('evm_sweep_leg_executions', 'destination_address'),
              ('evm_sweep_transaction_links', 'source_address'),
              ('evm_sweep_transaction_links', 'destination_address'),
              ('evm_sweep_canonical_reorg_cases', 'source_address'),
              ('evm_sweep_canonical_reorg_cases', 'destination_address')
          ) AS t(table_name, column_name)
    LOOP
        EXECUTE format(
            'SELECT count(*) FROM public.%I WHERE %I !~ ''^0x[0-9a-f]{40}$''',
            target.table_name, target.column_name) INTO offending;
        IF offending > 0 THEN
            RAISE EXCEPTION
                'refusing to downgrade: %.% holds % non-EVM address(es)',
                target.table_name, target.column_name, offending
                USING ERRCODE = '55000';
        END IF;
    END LOOP;

    -- No hash refusals: the up migration widens no hash column, because every
    -- chain in this deployment stores the 0x-prefixed form already.
END;
$$;

DROP TRIGGER tron_sweep_transaction_intents_immutable
    ON public.tron_sweep_transaction_intents;
DROP TRIGGER tron_sweep_transaction_intents_validate
    ON public.tron_sweep_transaction_intents;
DROP FUNCTION public.reject_tron_sweep_transaction_intent_mutation();
DROP FUNCTION public.validate_new_tron_sweep_transaction_intent();
DROP TABLE public.tron_sweep_transaction_intents;

-- Statuses back to the migration 30 and migration 26 domains.
ALTER TABLE public.evm_sweep_leg_executions
    DROP CONSTRAINT ck_evm_sweep_leg_executions_status,
    ADD CONSTRAINT ck_evm_sweep_leg_executions_status CHECK (status IN (
        'queued','signing','broadcast','reconciliation_required',
        'failed','operator_attention','cancelled','settled','reorg_pending'
    ));

ALTER TABLE public.evm_sweep_nonce_allocations
    DROP CONSTRAINT evm_sweep_nonce_allocations_status_check,
    ADD CONSTRAINT evm_sweep_nonce_allocations_status_check CHECK (status IN (
        'allocated','signed','broadcast','reconciliation_required',
        'confirmed','replaced','operator_attention'
    )),
    DROP CONSTRAINT ck_evm_sweep_nonce_allocations_lifecycle,
    ADD CONSTRAINT ck_evm_sweep_nonce_allocations_lifecycle CHECK (
        (
            status = 'allocated' AND signed_at IS NULL AND
            broadcast_at IS NULL AND terminal_at IS NULL
        ) OR (
            status = 'signed' AND signed_at IS NOT NULL AND
            broadcast_at IS NULL AND terminal_at IS NULL
        ) OR (
            status = 'broadcast' AND signed_at IS NOT NULL AND
            broadcast_at IS NOT NULL AND terminal_at IS NULL
        ) OR (
            status = 'reconciliation_required' AND signed_at IS NOT NULL AND
            terminal_at IS NULL
        ) OR (
            status IN ('confirmed','replaced') AND signed_at IS NOT NULL AND
            broadcast_at IS NOT NULL AND terminal_at IS NOT NULL
        ) OR (
            status = 'operator_attention' AND signed_at IS NOT NULL AND
            terminal_at IS NOT NULL
        )
    );

-- The hold lifecycle back to migration 28's text, verbatim.
ALTER TABLE public.evm_sweep_fee_reservations
    DROP CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle,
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

-- Addresses back to EVM-only. The PostgreSQL-generated names the up migration
-- replaced are not restorable, so these keep the explicit names; the expressions
-- are byte-identical to migrations 26, 28 and 30, including the reorg case's
-- source_address having no burn exclusion.
--
-- No hash constraints appear here because the up migration modifies none.
ALTER TABLE public.evm_sweep_transaction_links
    DROP CONSTRAINT ck_evm_sweep_transaction_links_source_address_shape,
    ADD CONSTRAINT ck_evm_sweep_transaction_links_source_address CHECK (
        source_address ~ '^0x[0-9a-f]{40}$' AND
        source_address <> '0x0000000000000000000000000000000000000000'
    ),
    DROP CONSTRAINT ck_evm_sweep_transaction_links_destination_address_shape,
    ADD CONSTRAINT ck_evm_sweep_transaction_links_destination_address CHECK (
        destination_address ~ '^0x[0-9a-f]{40}$' AND
        destination_address <> '0x0000000000000000000000000000000000000000' AND
        destination_address <> source_address
    );

ALTER TABLE public.evm_sweep_canonical_reorg_cases
    DROP CONSTRAINT ck_evm_sweep_canonical_reorg_cases_source_address_shape,
    ADD CONSTRAINT ck_evm_sweep_canonical_reorg_cases_source_address
        CHECK (source_address ~ '^0x[0-9a-f]{40}$'),
    DROP CONSTRAINT ck_evm_sweep_canonical_reorg_cases_destination_address_shape,
    ADD CONSTRAINT ck_evm_sweep_canonical_reorg_cases_destination_address CHECK (
        destination_address ~ '^0x[0-9a-f]{40}$' AND
        destination_address <> source_address
    );

ALTER TABLE public.evm_sweep_leg_executions
    DROP CONSTRAINT ck_evm_sweep_leg_executions_source_address_shape,
    ADD CONSTRAINT ck_evm_sweep_leg_executions_source_address CHECK (
        source_address ~ '^0x[0-9a-f]{40}$' AND
        source_address <> '0x0000000000000000000000000000000000000000'
    ),
    DROP CONSTRAINT ck_evm_sweep_leg_executions_destination_address_shape,
    ADD CONSTRAINT ck_evm_sweep_leg_executions_destination_address CHECK (
        destination_address ~ '^0x[0-9a-f]{40}$' AND
        destination_address <> '0x0000000000000000000000000000000000000000' AND
        destination_address <> source_address
    );

-- ── The six lifecycle functions, restored verbatim ─────────────────────────
--
-- These bodies were extracted mechanically from migrations 26, 28, 30 and 33
-- rather than retyped, for the same reason the up migration restates them in
-- full: a hand-written "restore" that omits a guard produces no error anywhere.

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_nonce_allocation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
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
    IF OLD.status IN ('confirmed','replaced','operator_attention') AND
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
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'allocated' AND
         NEW.status IN ('signed','reconciliation_required','operator_attention')) OR
        (OLD.status = 'signed' AND
         NEW.status IN ('broadcast','reconciliation_required','operator_attention')) OR
        (OLD.status = 'broadcast' AND
         NEW.status IN (
             'confirmed','replaced','reconciliation_required','operator_attention'
         )) OR
        (OLD.status = 'reconciliation_required' AND
         NEW.status IN (
             'signed','broadcast','confirmed','replaced','operator_attention'
         ))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep nonce allocation status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_leg_execution()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    has_nonce_allocation BOOLEAN;
    has_open_reorg_case BOOLEAN;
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
    IF OLD.status IN ('failed','operator_attention','cancelled') AND
       NEW IS DISTINCT FROM OLD THEN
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
         NEW.status IN ('broadcast','operator_attention')) OR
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

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_fee_reservation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    locked_account UUID;
    settled_total NUMERIC;
    settled_count INTEGER;
    completing_count INTEGER;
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
        IF settled_count = 0 OR completing_count <> 1 OR
           settled_total > NEW.amount THEN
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
    ELSE
        RAISE EXCEPTION 'EVM sweep execution, nonce allocation, attempt, and reconciliation states are split'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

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
                   -- Two legs share one hold, so the first to settle leaves it
                   -- active: it is still paying for the second. Which of the
                   -- two states is correct is decided below, by counting the
                   -- fees actually charged against it.
                   execution.status IN ('settled','reorg_pending') AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status IN ('active','consumed')
                   )
               ) OR (
                   -- A parked execution keeps whichever hold state it held when
                   -- it parked: consumed if it had already settled, active if it
                   -- never got that far. Which one is not the schema's business
                   -- once a human owns the row, but it must still be one of them.
                   execution.status = 'operator_attention' AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status IN ('active','consumed')
                   )
               ) OR (
                   execution.status NOT IN (
                       'cancelled','settled','reorg_pending','operator_attention'
                   ) AND NOT (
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
                   -- A nonce-bearing execution must never lose its hold. The
                   -- accepted set is active-or-consumed rather than active alone
                   -- so a settled leg that later parked still satisfies it; the
                   -- arms above already pin the exact hold for every status that
                   -- is not parked.
                   execution.status NOT IN ('settled','reorg_pending') AND
                   (session.status <> 'planned' OR
                    item.status <> 'reserved' OR
                    reservation.status NOT IN ('active','consumed')) AND EXISTS (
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

COMMIT;
