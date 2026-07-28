BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 72 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Migration 72 — an item that cannot be observed stops the whole asset.
--
-- # The defect
--
-- The reservation stage picks a queued item, reads its balances from the node,
-- prices the transfer and commits a fee hold. Every failure before that commit
-- is durably invisible: no row is written on a failed observation, so the item
-- stays 'queued' with nothing recorded about why.
--
-- A permanently unobservable item — an address whose node balance sits below
-- what the ledger confirmed, a token contract that reverts balanceOf, a wallet
-- whose confirmed projection is corrupt — is therefore retried forever. And
-- because migration 61 refuses to close a session that still has a queued item,
-- and uq_evm_sweep_sessions_active_asset admits only one open session per asset,
-- ONE bad item stops that asset being swept at all, for every wallet, forever.
-- Silently: the lane keeps ticking and keeps reporting success.
--
-- lane.go already softens the blast radius by drawing the candidate at random
-- from the first fifty eligible items, which bounds how often a poison item is
-- picked. It does not bound how long it lives, and the comment there says so.
--
-- # The fix, and why 'skipped' is the right terminal state
--
-- A durable attempt counter with a bound, and at the bound the item leaves the
-- lane as 'skipped' with a reason code naming the exhaustion. The columns mirror
-- evm_sweep_sessions, which has had exactly this shape (attempt_count,
-- max_attempts, last_attempt_at, failure_code) since migration 18.
--
-- 'skipped' rather than a new operator status, because skipping is RECOVERABLE
-- here and a parked status would not be: since migration 71 a round closes and
-- the next one re-enrols the same wallet at the same address, so an item skipped
-- for exhaustion is retried from scratch on the next session with a fresh
-- observation. What must not happen is the round never closing, and that is
-- exactly what this ends. failure_code keeps the diagnosis on the row.
--
-- No transition needs to be added: queued -> skipped has been legal since
-- migration 18 and ck_evm_sweep_items_skip already demands a reason code. The
-- lifecycle trigger's terminal-immutability arm already freezes these columns
-- once the item is terminal.

-- Sessions before items, the order migrations 25 and 30 established.
LOCK TABLE public.evm_sweep_sessions IN SHARE ROW EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items IN SHARE ROW EXCLUSIVE MODE;

ALTER TABLE public.evm_sweep_items
    ADD COLUMN attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    ADD COLUMN max_attempts INTEGER NOT NULL DEFAULT 5 CHECK (max_attempts > 0),
    ADD COLUMN last_attempt_at TIMESTAMPTZ(6),
    ADD COLUMN failure_code VARCHAR(100),
    ADD CONSTRAINT ck_evm_sweep_items_attempts
        CHECK (attempt_count <= max_attempts),
    -- A count with no evidence behind it is a number nobody can act on, and a
    -- diagnosis with no count behind it cannot be bounded. They move together.
    ADD CONSTRAINT ck_evm_sweep_items_attempt_evidence CHECK (
        (
            attempt_count = 0 AND last_attempt_at IS NULL AND failure_code IS NULL
        ) OR (
            attempt_count > 0 AND last_attempt_at IS NOT NULL AND
            failure_code IS NOT NULL AND btrim(failure_code) <> '' AND
            last_attempt_at >= created_at
        )
    );

-- The reservation stage is the only writer, and it runs as this role.
GRANT UPDATE (attempt_count, last_attempt_at, failure_code)
    ON public.evm_sweep_items TO fiatless_sweep_writer;

COMMIT;
