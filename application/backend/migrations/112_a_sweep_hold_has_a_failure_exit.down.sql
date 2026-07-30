BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 112 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Restores both guards to their pre-112 definitions verbatim. Any item already
-- skipped with 'preparation_attempts_exhausted', or hold already released with it,
-- stays as it is: both are terminal and immutable, and the down migration only
-- withdraws the ability to create new ones.

-- Sessions first, then items, then their children — the order migrations 25, 30
-- and 71 take. A rollback that reaches an execution table first deadlocks against
-- a live queue writer instead of refusing cleanly, which is what
-- TestEveryRollbackTakesTheSessionLockFirst exists to catch.
LOCK TABLE public.evm_sweep_sessions IN SHARE ROW EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items IN SHARE ROW EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_leg_executions IN SHARE ROW EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_fee_reservations IN SHARE ROW EXCLUSIVE MODE;

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog'
AS $function$
DECLARE
    has_expired_unsent_execution BOOLEAN;
    has_consumed_fee_hold BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep items cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.session_id IS DISTINCT FROM OLD.session_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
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

    -- The proof for the expired-unsent arm, read once and only when needed.
    has_expired_unsent_execution := FALSE;
    IF OLD.status = 'reserved' AND NEW.status = 'skipped' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.status = 'expired_unsent'
        ) INTO has_expired_unsent_execution;
        IF NOT has_expired_unsent_execution THEN
            RAISE EXCEPTION
                'a reserved EVM sweep item may only be skipped once its execution expired unsent'
                USING ERRCODE = '55000';
        END IF;
        -- ck_evm_sweep_items_skip already demands a non-blank reason. Pinning the
        -- exact value is what stops this arm being reused for an unrelated skip:
        -- a released hold must always be traceable to the proof that justified it.
        IF NEW.skip_reason_code IS DISTINCT FROM 'expired_unsent' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item requires the expired_unsent reason code'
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
               AND reservation.project_id = NEW.project_id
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
         has_expired_unsent_execution) OR
        (OLD.status = 'reserved' AND NEW.status = 'settled' AND
         has_consumed_fee_hold)
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep item status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_fee_reservation()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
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
            NEW.release_reason_code IN (
                'session_cancelled','expired_without_inclusion'
            ) AND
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
$function$;

CREATE OR REPLACE FUNCTION public.assert_evm_sweep_execution_parent_consistency(checked_session_id uuid)
 RETURNS void
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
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
                               reservation.release_reason_code =
                                   'expired_without_inclusion' AND
                               EXISTS (
                                   SELECT 1
                                     FROM public.evm_sweep_leg_executions AS sibling
                                    WHERE sibling.fee_reservation_id =
                                              execution.fee_reservation_id
                                      AND sibling.id <> execution.id
                                      AND sibling.status = 'expired_unsent'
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
                       session.status = 'planned' AND
                       item.status IN ('reserved','settled') AND
                       reservation.status IN ('active','consumed')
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
                       reservation.release_reason_code = 'expired_without_inclusion'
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
$function$;

ALTER TABLE public.evm_sweep_fee_reservations
    DROP CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle,
    ADD CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle CHECK (((((status)::text = 'active'::text) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NULL) AND (settlement_posting_id IS NULL)) OR (((status)::text = 'released'::text) AND ((release_reason_code)::text = ANY ((ARRAY['session_cancelled'::character varying, 'expired_without_inclusion'::character varying])::text[])) AND (released_by IS NOT NULL) AND (btrim((released_by)::text) <> ''::text) AND (terminal_at IS NOT NULL) AND (updated_at >= terminal_at) AND (settlement_posting_id IS NULL)) OR (((status)::text = 'consumed'::text) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NOT NULL) AND (updated_at >= terminal_at) AND (settlement_posting_id IS NOT NULL))));

COMMIT;
