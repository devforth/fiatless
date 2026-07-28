BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 71 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Migration 71 — a swept address can be swept again, and one asset at an
-- address cannot starve another.
--
-- # Defect 1: a successful sweep never ends
--
-- Settlement moves the leg execution to 'settled' and the fee hold to
-- 'consumed', and stops there. The ITEM stays 'reserved' forever: migration 25
-- gave it only two exits from 'reserved' (cancelled, and — since migration 38 —
-- skipped after an expiry that proved the bytes never landed), and success is
-- neither.
--
-- uq_evm_sweep_items_active_lane then keeps that address out of every later
-- session, because its predicate is `status IN ('queued','reserved')`. So an
-- address sweeps exactly once, ever, and every later deposit to it is enrolled
-- as a skipped `address_lane_busy` item — silently, because a lane that enrols
-- an address and immediately skips it looks exactly like a lane with nothing to
-- sweep there.
--
-- The repeatability test that exists (TestEVMSweepSessionsRepeatSoLaterWallets
-- AreSwept) reopens the lane by hand-writing `status = 'skipped'`, which is why
-- this survived: it proved the SESSION can finish, never that a SETTLED item
-- releases its address.
--
-- 'settled' is therefore a new terminal item status, reachable only from
-- 'reserved' and only against a CONSUMED fee hold. The hold is the proof: the
-- commit-time barrier in assert_evm_sweep_execution_parent_consistency already
-- says a hold is consumed exactly when every leg its plan called for has
-- charged its fee, so "the hold is consumed" is precisely "this item's sweep
-- finished, all of it". Nothing weaker is admitted, and in particular no writer
-- can settle an item whose second leg is still in flight.
--
-- # Defect 2: one asset at an address starves the others
--
-- uq_evm_sweep_items_active_lane is keyed on (blockchain_id, source_address)
-- with no asset in it. A round opens one session per sweepable ASSET, so
-- whichever session enrols an address first takes its lane and every other
-- asset's session records that address as `address_lane_busy` — a TERMINAL
-- skip, for the whole round, with no fairness rule and no retry. A wallet
-- holding native ETH and USDC has one of the two swept per round at best, and
-- which one is decided by planning order.
--
-- The key gains chain_asset_id. Two assets at one address may now both be
-- ENROLLED.
--
-- # Two assets at one address still may not sign concurrently
--
-- They must not: both spend from the same account, so two concurrent legs would
-- draw two nonces from one cursor outside the shared allocation, and a fee hold
-- sized against one plan's balance observation would be spent by the other.
--
-- That exclusion is NOT this index's job and never was — it is
-- validate_new_evm_sweep_fee_reservation's, which takes
-- acquire_evm_address_lane_lock and then refuses the insert with SQLSTATE 40001
-- if active_evm_address_lanes already names the address. That guard covers
-- withdrawals and sweeps alike, and it releases as soon as the hold leaves
-- 'active'. So after this change a second asset at a busy address is DEFERRED
-- (ErrAddressLaneBusy, retried on the next reservation tick) instead of being
-- terminally skipped for the round. The mutual exclusion is unchanged; only the
-- unfair, permanent half of it is gone.

-- Sessions first, then items, then their children. Migrations 25 and 30 take
-- these tables in exactly this order; a migration that reversed it would
-- deadlock against any of them, and against the ordinary QueueSession writer,
-- with a 40P01 that names neither statement.
LOCK TABLE public.evm_sweep_sessions IN SHARE ROW EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items IN SHARE ROW EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_fee_reservations,
           public.evm_sweep_leg_executions IN SHARE ROW EXCLUSIVE MODE;

-- ── 1. The terminal status ─────────────────────────────────────────────────
ALTER TABLE public.evm_sweep_items
    DROP CONSTRAINT evm_sweep_items_status_check,
    ADD CONSTRAINT evm_sweep_items_status_check
        CHECK (status IN ('queued','reserved','settled','skipped','cancelled'));

-- ── 2. The active lane is per asset ────────────────────────────────────────
--
-- 'settled' is absent from the predicate, which is the whole point of step 1:
-- a finished item stops occupying its address.
DROP INDEX public.uq_evm_sweep_items_active_lane;
CREATE UNIQUE INDEX uq_evm_sweep_items_active_lane
    ON public.evm_sweep_items (blockchain_id, chain_asset_id, source_address)
    WHERE status IN ('queued','reserved');

-- ── 3. The item lifecycle learns the new arm ───────────────────────────────
--
-- Restated IN FULL from migration 38. CREATE OR REPLACE FUNCTION takes the
-- whole body, so restating only the transition table would silently delete the
-- identity- and terminal-immutability guards above it.
CREATE OR REPLACE FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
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
$$;

-- ── 4. The hold/item pairing learns the new arm ────────────────────────────
--
-- Restated IN FULL from migration 36. The only edits are the three places that
-- said `item.status = 'reserved'` about a hold that is no longer active work:
--
--   active   hold  <-> item 'reserved'  (unchanged: money is in flight)
--   consumed hold  <-> item 'settled'   (new: the sweep finished)
--
-- The pairing is kept EXACT in both directions rather than widened to
-- "reserved or settled". Settlement consumes the hold and settles the item in
-- one transaction and these triggers are DEFERRABLE INITIALLY DEFERRED, so the
-- intermediate state is never visible; accepting it anyway would admit a
-- permanent consumed-hold/reserved-item row, which is the exact state this
-- migration exists to make impossible.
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
                reservation.release_reason_code = 'expired_without_inclusion' AND (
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

-- ── 5. The execution/parent barrier learns the new arm ─────────────────────
--
-- Restated IN FULL from migration 36, edited only where an arm named
-- `item.status = 'reserved'` for an execution whose hold may already be
-- consumed. Those three arms become 'reserved' or 'settled', because the item
-- is now settled exactly when the hold is consumed and the hold-side arms in
-- assert_evm_sweep_reservation_consistency already pin which of the two it is.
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
                   -- fees actually charged against it — and the item follows
                   -- the hold, reserved while it is active and settled once it
                   -- is consumed.
                   execution.status IN ('settled','reorg_pending') AND NOT (
                       session.status = 'planned' AND
                       item.status IN ('reserved','settled') AND
                       reservation.status IN ('active','consumed')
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
$$;

COMMIT;
