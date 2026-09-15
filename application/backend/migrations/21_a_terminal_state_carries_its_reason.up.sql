BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 21 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 21 — four more CHECKs that read as a guarantee and enforce nothing.
--
-- Version 20 closed one instance of this and named it: a CHECK passes when its
-- expression evaluates to NULL, and `NULL ~ '^0x...'` is NULL rather than
-- false, so `ck_evm_sweep_broadcast_attempts_result` admitted an accepted
-- broadcast carrying no provider reference. What that version did NOT do is ask
-- whether the same mistake was made anywhere else. It was, four times, in the
-- same lane, and every one was found by asking the catalog the same question:
--
--   a NULLABLE column that some arm COMPARES (=, ~, = ANY) while no arm
--   requires it IS NOT NULL
--
-- Each one is a terminal state whose REASON is format-checked but never
-- required, so the row can record that something ended without recording why:
--
--   ck_evm_sweep_sessions_cancellation          cancel_reason_code
--   ck_evm_sweep_reconciliation_resolution      resolution_code
--   ck_evm_sweep_reconciliation_error           last_safe_error_code
--   ck_evm_sweep_fee_reservations_lifecycle     release_reason_code
--
-- Confirmed by INSERT rather than by reading, because three-valued logic is
-- exactly where reading goes wrong: each constraint was mirrored onto a scratch
-- table, the reasonless row was ADMITTED, and a row carrying a MALFORMED reason
-- was refused -- the second half being the control that proves the probe was
-- reaching the constraint at all.
--
-- WHY THIS IS WORSE THAN A MISSING COLUMN. These are the columns an operator
-- reads when money is stuck: why a sweep session was cancelled, why a
-- reconciliation case was closed, why a fee hold was released, what the last
-- error was. A NULL there is indistinguishable from "nobody has looked yet",
-- and the constraint that was supposed to make that state unreachable is the
-- reason nobody checks it in code.
--
-- WHAT IS DELIBERATELY NOT CHANGED. A nullable column compared under the
-- `(col IS NULL) OR (col ~ ...)` idiom is the OPTIONAL-FIELD pattern and is
-- correct: NULL means "not applicable" and the format is enforced when a value
-- is present. evm_sweep_canonical_reorg_cases' attention_reason_code is one,
-- and its presence is required by the lifecycle CHECK on the same table, which
-- is how this is supposed to be written. So is
-- ck_evm_sweep_nonce_allocations_nonce, whose companion
-- ck_evm_sweep_nonce_allocations_nonce_by_shape requires the nonce exactly for
-- the address family that has one. Blanket-wrapping every CHECK in
-- COALESCE(..., false) would break both, and would turn every "not applicable"
-- column in the schema into a required one.

-- A cancelled sweep session says who cancelled it and when. Now it also has to
-- say why: the `= 'cancelled_before_sign'` comparison went NULL when the column
-- was, taking its whole arm to NULL while the other arm was plainly false.
ALTER TABLE evm_sweep_sessions
    DROP CONSTRAINT ck_evm_sweep_sessions_cancellation;

ALTER TABLE evm_sweep_sessions
    ADD CONSTRAINT ck_evm_sweep_sessions_cancellation CHECK (
        (status = 'cancelled'
            AND cancelled_by IS NOT NULL AND btrim(cancelled_by) <> ''
            AND cancel_reason_code IS NOT NULL
            AND cancel_reason_code = 'cancelled_before_sign'
            AND cancelled_at IS NOT NULL
            AND cancelled_at >= created_at AND updated_at >= cancelled_at
            AND lease_owner IS NULL AND lease_acquired_at IS NULL
            AND lease_expires_at IS NULL)
        OR (status <> 'cancelled'
            AND cancelled_by IS NULL AND cancel_reason_code IS NULL
            AND cancelled_at IS NULL)
    );

-- A resolved reconciliation case names the resolution. This is the one that
-- decides whether a transaction the lane lost track of was found again or
-- rebroadcast, so "resolved, reason unknown" is the worst row in the table.
ALTER TABLE evm_sweep_reconciliation_cases
    DROP CONSTRAINT ck_evm_sweep_reconciliation_resolution;

ALTER TABLE evm_sweep_reconciliation_cases
    ADD CONSTRAINT ck_evm_sweep_reconciliation_resolution CHECK (
        (status = 'resolved'
            AND resolution_code IS NOT NULL
            AND resolution_code IN ('observed_exact_transaction', 'rebroadcast_accepted')
            AND resolution_actor_id IS NOT NULL AND btrim(resolution_actor_id) <> ''
            AND resolved_at IS NOT NULL)
        OR (status <> 'resolved'
            AND resolution_code IS NULL AND resolution_actor_id IS NULL
            AND resolved_at IS NULL)
    );

-- An error time and an error code travel together in both directions. The old
-- spelling enforced only the direction that cannot happen by accident.
ALTER TABLE evm_sweep_reconciliation_cases
    DROP CONSTRAINT ck_evm_sweep_reconciliation_error;

ALTER TABLE evm_sweep_reconciliation_cases
    ADD CONSTRAINT ck_evm_sweep_reconciliation_error CHECK (
        (last_safe_error_code IS NULL AND last_error_at IS NULL)
        OR (last_safe_error_code IS NOT NULL
            AND last_safe_error_code ~ '^[a-z][a-z0-9_]{0,99}$'
            AND last_error_at IS NOT NULL)
    );

-- A released fee hold says why it was released. The released arm is the only
-- one of the three that names a reason at all, and it was the one that could
-- go NULL.
ALTER TABLE evm_sweep_fee_reservations
    DROP CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle;

ALTER TABLE evm_sweep_fee_reservations
    ADD CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle CHECK (
        (status = 'active'
            AND release_reason_code IS NULL AND released_by IS NULL
            AND terminal_at IS NULL AND settlement_posting_id IS NULL)
        OR (status = 'released'
            AND release_reason_code IS NOT NULL
            AND release_reason_code IN ('session_cancelled', 'expired_without_inclusion',
                                        'preparation_attempts_exhausted')
            AND released_by IS NOT NULL AND btrim(released_by) <> ''
            AND terminal_at IS NOT NULL AND updated_at >= terminal_at
            AND settlement_posting_id IS NULL)
        OR (status = 'consumed'
            AND release_reason_code IS NULL AND released_by IS NULL
            AND terminal_at IS NOT NULL AND updated_at >= terminal_at
            AND settlement_posting_id IS NOT NULL)
    );

-- Every ALTER above validates the existing rows, so a deployment already
-- holding one of these reasonless rows fails here rather than carrying it
-- forward invisibly. And the constraints are proved to be the intended ones the
-- same way version 20 proved its own: a DROP of a misspelled name fails loudly,
-- but an ADD under a misspelled name would sit there unenforced.
DO $proof$
DECLARE
    expected TEXT[] := ARRAY[
        'ck_evm_sweep_sessions_cancellation',
        'ck_evm_sweep_reconciliation_resolution',
        'ck_evm_sweep_reconciliation_error',
        'ck_evm_sweep_fee_reservations_lifecycle'
    ];
    name TEXT;
    definition TEXT;
BEGIN
    FOREACH name IN ARRAY expected LOOP
        SELECT pg_get_constraintdef(oid) INTO definition
          FROM pg_constraint WHERE conname = name AND contype = 'c';
        IF definition IS NULL THEN
            RAISE EXCEPTION 'migration 21 did not install %', name USING ERRCODE = '23514';
        END IF;
    END LOOP;

    -- And that the hole is actually closed, asked of the catalog with the same
    -- query that found these four in the first place: no nullable column may be
    -- compared by one of these constraints without some arm requiring it.
    SELECT string_agg(DISTINCT c.conname || '.' || a.attname, ', ') INTO name
      FROM pg_constraint c
      JOIN unnest(c.conkey) AS k(attnum) ON true
      JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum
     WHERE c.contype = 'c'
       AND c.conname = ANY (expected)
       AND NOT a.attnotnull
       AND pg_get_constraintdef(c.oid) ~ ('\(?' || a.attname || '\)?(::[a-z ]+)? (~|=) ')
       AND pg_get_constraintdef(c.oid) !~ (a.attname || '\)?(::[a-z ]+)? IS NOT NULL')
       AND pg_get_constraintdef(c.oid) !~ ('\(?' || a.attname || '\)?(::[a-z ]+)? IS NULL\) OR');
    IF name IS NOT NULL THEN
        RAISE EXCEPTION 'migration 21 left a compared-but-never-required column: %', name
            USING ERRCODE = '23514';
    END IF;
END;
$proof$;

COMMIT;
