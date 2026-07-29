BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 111 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Migration 111 — one wallet that cannot be enrolled must not hide the rest.
--
-- # What was wrong
--
-- Pre-cutover enrollment walks active wallets at history_sync_status='pending'
-- oldest first and enrolls them one transaction at a time. A wallet that fails
-- rolled its own transaction back and ABORTED THE PASS, and the next pass began
-- at the same ORDER BY created_at, id — so it selected the same wallet, failed
-- the same way, and every wallet behind it waited forever.
--
-- Nothing reported that. The failing wallet stayed 'pending', which is the
-- state a wallet that has simply not been reached yet is also in, and the six
-- consolidation queries require 'completed'. The visible symptom is a
-- deployment whose deposit addresses are never swept, with a healthy queue and
-- no error anywhere.
--
-- # What these columns are for
--
-- history_enrollment_attempts is the durable bound. A transient reason to defer
-- — a live checkpoint that has gone stale, an asset revision the scanner has
-- not adopted yet — increments it and the pass moves on; the count is also the
-- leading ORDER BY key, so a wallet that has failed once is tried after every
-- wallet that has failed fewer times. Head-of-line starvation stops being
-- possible rather than being made less likely.
--
-- When the bound is reached the row transitions to history_sync_status='failed'
-- with a failure code, which removes it from the pending set and puts it in
-- front of an operator: `fiatless history-failed` lists it and
-- `fiatless history-resume` returns it to 'pending'. The counter is reset by
-- that same transition, so a resumed wallet gets its budget back and the
-- operator action is not a no-op.
--
-- It is reset by a SUCCESSFUL enrollment too, in the transaction that creates
-- the jobs. The count is consecutive failures, not lifetime ones: without that
-- reset the attempts a wallet spent before succeeding are charged against the
-- next cycle, and a healthy wallet resumed after an unrelated job failure can
-- be failed again by its first transient reason.
--
-- A deterministic failure — this network has no history plan, a requested asset
-- no provider stream covers — does not consume the budget one attempt at a
-- time. Nothing about retrying it can change the answer, so it takes the failed
-- transition on its first attempt.
--
-- history_enrollment_error is the operator's evidence and is bounded by the
-- writer. It is NOT the public failure message: history_sync_failure_message
-- remains the only thing an API consumer sees.

ALTER TABLE public.deposit_wallets
    ADD COLUMN history_enrollment_attempts INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN history_enrollment_error TEXT,
    ADD COLUMN history_enrollment_error_at TIMESTAMPTZ(6);

ALTER TABLE public.deposit_wallets
    ADD CONSTRAINT ck_deposit_wallets_history_enrollment_attempts
        CHECK (history_enrollment_attempts >= 0),
    -- An error with no time, or a time with no error, is a half-written record
    -- that reads as evidence. Same shape as ck_deposit_wallets_error.
    ADD CONSTRAINT ck_deposit_wallets_history_enrollment_error CHECK (
        (history_enrollment_error IS NULL AND history_enrollment_error_at IS NULL) OR
        (history_enrollment_error IS NOT NULL AND btrim(history_enrollment_error) <> '' AND
         history_enrollment_error_at IS NOT NULL)
    );

-- The enrollment scan's exact shape: active pending wallets of one network,
-- least-failed first. Partial, because every other row in this table is
-- irrelevant to it.
CREATE INDEX idx_deposit_wallets_history_enrollment
    ON public.deposit_wallets (blockchain_id, history_enrollment_attempts, created_at, id)
    WHERE status = 'active' AND history_sync_status = 'pending';

COMMENT ON COLUMN public.deposit_wallets.history_enrollment_attempts IS
    'Consecutive failed pre-cutover history enrollment attempts. Leading sort key of the enrollment scan; reset by the failed transition and by a successful enrollment.';
COMMENT ON COLUMN public.deposit_wallets.history_enrollment_error IS
    'Operator-facing reason the last enrollment attempt failed. Never returned by the external API.';

COMMIT;
