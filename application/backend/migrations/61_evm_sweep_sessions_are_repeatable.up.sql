BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 61 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Migration 61 — a sweep session can finish, so the next one can start.
--
-- # The defect
--
-- uq_evm_sweep_sessions_active_asset admits ONE session per
-- (project, blockchain, asset) while its status is queued/planning/planned, and
-- a session that plans successfully lands in 'planned' and stays there: the only
-- exits are 'failed' and 'cancelled', and both are incidents. So the first tick
-- of a lane opened one session per project/asset, enrolled the deposit wallets
-- that existed at that instant, and every wallet created afterwards was invisible
-- to sweeping forever. Silently — the lane kept running and kept reporting
-- success, which is this codebase's most-repeated failure shape.
--
-- A session cannot simply be re-planned instead. planning_cutoff_at is frozen at
-- creation and every enrolment predicate is bounded by it
-- (deposit.created_at <= cutoff, and three more), so a session is by
-- construction "the wallets that existed at time T". Sweeping again means a new
-- session, which means the old one has to stop being open.
--
-- # Why a completed_at column and not a 'completed' status
--
-- The obvious change — add 'completed' to the status CHECK — would silently
-- break five plpgsql guards that read this column. assert_evm_sweep_reservation_
-- consistency, assert_evm_sweep_execution_parent_consistency,
-- validate_new_evm_sweep_fee_reservation and validate_new_evm_sweep_leg_execution
-- all require session.status = 'planned' for evidence that already exists: a
-- CONSUMED fee hold, for instance, must belong to a 'planned' session forever.
-- Moving a fully settled session to another status would make every one of those
-- assertions raise on the next unrelated write.
--
-- The status is the PLANNING outcome and stays true forever once reached. What
-- ends is the session's enrolment window, and that is what completed_at records.
-- Every existing guard keeps its meaning untouched; only the partial unique index
-- and the lane's candidate selector learn about it.
--
-- # What "finished" means, and who writes it
--
-- Written by the sweep lane's session task (internal/evmsweep/lane.go), for a
-- planned session with:
--   * no item still 'queued'      — nothing left to reserve, so nothing is
--                                   stranded by closing the window. An item is
--                                   only reservable while its session is
--                                   'planned', so completing early would strand
--                                   customer balances with no error anywhere.
--   * no fee reservation 'active' — nothing in flight. A live hold means a
--                                   signed or broadcast leg whose money has not
--                                   landed.
-- Both are re-checked in the trigger below, because the invariant is about money
-- and the app-side WHERE clause is only true of the writer that exists today.
--
-- A hold that is stuck 'active' is not a deadlock: the expired-unsent reaper
-- (migration 38) releases it and skips its item, which is what lets the session
-- finish and the asset be swept again.

ALTER TABLE public.evm_sweep_sessions
    ADD COLUMN completed_at TIMESTAMPTZ(6),
    ADD CONSTRAINT ck_evm_sweep_sessions_completion CHECK (
        completed_at IS NULL OR (
            status = 'planned' AND completed_at >= created_at AND
            updated_at >= completed_at
        )
    );

-- The one behavioural change: a completed session no longer occupies its asset.
DROP INDEX public.uq_evm_sweep_sessions_active_asset;
CREATE UNIQUE INDEX uq_evm_sweep_sessions_active_asset
    ON public.evm_sweep_sessions (project_id, blockchain_id, chain_asset_id)
    WHERE status IN ('queued','planning','planned') AND completed_at IS NULL;

-- Restated in full: CREATE OR REPLACE takes the whole body, and the migration-25
-- text is reproduced verbatim apart from the two completion arms.
CREATE OR REPLACE FUNCTION public.protect_evm_sweep_session_pre_sign_lifecycle()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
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

-- The lane worker runs as this role and is the only writer of the column.
GRANT UPDATE (completed_at) ON public.evm_sweep_sessions TO fiatless_sweep_writer;

COMMIT;
