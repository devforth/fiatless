BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 33 down must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Downgrade refuses rather than discards. A gas top-up execution or a fee
-- settlement record is durable money evidence that the migration-28 shape
-- cannot express, so dropping back would either lose it or leave a hold that
-- can never be closed.
--
-- Locks are taken session-first, matching migrations 27, 28 and 30, so a
-- concurrent sweep transaction cannot deadlock against this one.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_erc20_plans IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_fee_reservations IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_leg_executions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_fee_settlements IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.evm_sweep_leg_executions WHERE kind = 'gas_top_up'
    ) THEN
        RAISE EXCEPTION 'refusing to downgrade: EVM sweep gas top-up executions exist'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (SELECT 1 FROM public.evm_sweep_fee_settlements) THEN
        RAISE EXCEPTION 'refusing to downgrade: EVM sweep fee settlements exist'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TRIGGER evm_sweep_fee_settlements_guard ON public.evm_sweep_fee_settlements;
DROP FUNCTION public.protect_evm_sweep_fee_settlement();
DROP TABLE public.evm_sweep_fee_settlements;

ALTER TABLE public.evm_sweep_leg_executions
    DROP CONSTRAINT ck_evm_sweep_leg_executions_kind,
    DROP CONSTRAINT ck_evm_sweep_leg_executions_plan_shape,
    DROP CONSTRAINT fk_evm_sweep_leg_executions_erc20_plan,
    ADD CONSTRAINT evm_sweep_leg_executions_kind_check CHECK (
        kind IN ('native_transfer','token_transfer')
    ),
    ADD CONSTRAINT ck_evm_sweep_leg_executions_plan_shape CHECK (
        (
            kind = 'native_transfer' AND
            native_plan_id IS NOT NULL AND
            erc20_plan_id IS NULL AND erc20_plan_leg_id IS NULL
        ) OR (
            kind = 'token_transfer' AND
            native_plan_id IS NULL AND
            erc20_plan_id IS NOT NULL AND erc20_plan_leg_id IS NOT NULL
        )
    ),
    ADD CONSTRAINT fk_evm_sweep_leg_executions_erc20_plan
        FOREIGN KEY (
            erc20_plan_id, evm_sweep_item_id, blockchain_id, chain_asset_id,
            plan_generation, source_address, destination_address
        )
        REFERENCES public.evm_sweep_erc20_plans(
            id, evm_sweep_item_id, blockchain_id, token_chain_asset_id,
            plan_generation, source_address, treasury_address
        )
        MATCH SIMPLE ON DELETE RESTRICT;

ALTER TABLE public.evm_sweep_erc20_plans
    DROP CONSTRAINT uq_evm_sweep_erc20_plans_execution_identity;

COMMENT ON COLUMN public.evm_sweep_leg_executions.destination_address IS
    'Logical beneficiary: the native recipient or ERC-20 treasury. The ERC-20 plan leg retains the transaction-envelope token contract.';

-- Migration 26's insert guard, restored verbatim.
CREATE OR REPLACE FUNCTION public.validate_new_evm_sweep_leg_execution()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    current_session_status TEXT;
    current_item_status TEXT;
    current_reservation_status TEXT;
    current_plan_generation BIGINT;
    current_native_plan_id UUID;
    current_erc20_plan_id UUID;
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
       AND item.project_id = session.project_id
       AND item.blockchain_id = session.blockchain_id
       AND item.chain_asset_id = session.chain_asset_id
      JOIN public.evm_sweep_fee_reservations AS reservation
        ON reservation.id = NEW.fee_reservation_id
       AND reservation.evm_sweep_item_id = item.id
       AND reservation.project_id = item.project_id
       AND reservation.blockchain_id = item.blockchain_id
     WHERE session.id = NEW.session_id
       AND session.project_id = NEW.project_id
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
               NEW.kind = 'token_transfer' AND
               current_native_plan_id IS NULL AND
               current_erc20_plan_id IS NOT DISTINCT FROM NEW.erc20_plan_id
           )
       ) THEN
        RAISE EXCEPTION 'EVM sweep leg execution must match its active exact reserved plan'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- Migration 28's fee-hold trigger, restored verbatim.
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

-- Migration 30's commit-time barrier, restored verbatim.
--
-- Migration 30, not 28. Migration 30 amended this function to understand a
-- reorged sweep: it added the 'reorg_pending' and 'operator_attention' arms and
-- relaxed the nonce-bearing rule to active-or-consumed. Restoring 28's text
-- here would silently revert all of that, and a parked or reorged leg would
-- then violate a barrier it was written to satisfy.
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
                   execution.status IN ('settled','reorg_pending') AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status = 'consumed'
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
END;
$$;

COMMIT;
