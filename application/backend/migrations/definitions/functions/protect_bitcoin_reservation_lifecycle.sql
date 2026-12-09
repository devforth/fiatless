-- Rule: a Bitcoin reservation keeps its identity, moves only along its lifecycle, never lowers its fencing token,
--   takes no lease once it ends and keeps its totals while active.
-- Mechanism: re-check only, before the update.
-- Without it: a stale worker's write could land after a newer one, or a reservation could claim value it never
--   held.
CREATE OR REPLACE FUNCTION public.protect_bitcoin_reservation_lifecycle() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.purpose IS DISTINCT FROM OLD.purpose OR
       NEW.created_by IS DISTINCT FROM OLD.created_by THEN
        RAISE EXCEPTION 'bitcoin reservation identity is immutable'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'active' AND NEW.status IN ('consumed', 'released')
    ) THEN
        RAISE EXCEPTION 'invalid bitcoin reservation status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    -- The fencing token only ever increases, and only while active. A token that
    -- could go backwards would let a stale worker's write land after a newer
    -- worker took over the same reservation.
    IF NEW.lease_fencing_token < OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'bitcoin reservation fencing token must not decrease'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status <> 'active' AND
       NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'a terminal bitcoin reservation cannot take a new lease'
            USING ERRCODE = '23514';
    END IF;

    -- Totals are fixed once the coins are attached. Growing them later would let
    -- a reservation claim value it never held.
    IF OLD.status = 'active' AND NEW.status = 'active' AND (
        NEW.reserved_amount_sat IS DISTINCT FROM OLD.reserved_amount_sat OR
        NEW.input_count IS DISTINCT FROM OLD.input_count
    ) THEN
        RAISE EXCEPTION 'bitcoin reservation totals are fixed while it is active'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_bitcoin_reservation_lifecycle() IS
    'Rule: a Bitcoin reservation keeps its identity, moves only along its lifecycle, never lowers its fencing '
    'token, takes no lease once it ends and keeps its totals while active. Mechanism: re-check only, before the '
    'update. Without it: a stale worker''s write could land after a newer one, or a reservation could claim value '
    'it never held.';

REVOKE ALL ON FUNCTION public.protect_bitcoin_reservation_lifecycle() FROM PUBLIC;

-- Rule: a Bitcoin reservation keeps its identity, moves only along its lifecycle, never lowers its fencing token,
--   takes no lease once it ends and keeps its totals while active.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_bitcoin_reservation_lifecycle.
-- Without it: a stale worker's write could land after a newer one, or a reservation could claim value it never
--   held.
CREATE OR REPLACE TRIGGER bitcoin_utxo_reservations_protect_lifecycle BEFORE UPDATE ON public.bitcoin_utxo_reservations FOR EACH ROW EXECUTE FUNCTION public.protect_bitcoin_reservation_lifecycle();
COMMENT ON TRIGGER bitcoin_utxo_reservations_protect_lifecycle ON public.bitcoin_utxo_reservations IS
    'Rule: a Bitcoin reservation keeps its identity, moves only along its lifecycle, never lowers its fencing '
    'token, takes no lease once it ends and keeps its totals while active. Mechanism: re-check only: BEFORE UPDATE '
    'row trigger running protect_bitcoin_reservation_lifecycle. Without it: a stale worker''s write could land '
    'after a newer one, or a reservation could claim value it never held.';
