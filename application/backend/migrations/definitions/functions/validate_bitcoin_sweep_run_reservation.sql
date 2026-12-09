-- Rule: a Bitcoin sweep run names an existing consolidation reservation of its own network.
-- Mechanism: re-check only, before the insert or update.
-- Without it: a consolidation could spend coins reserved for a payout, or another network's.
CREATE OR REPLACE FUNCTION public.validate_bitcoin_sweep_run_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    reservation_purpose TEXT;
    reservation_blockchain UUID;
BEGIN
    IF NEW.reservation_id IS NULL THEN
        RETURN NEW;
    END IF;
    SELECT purpose, blockchain_id
      INTO reservation_purpose, reservation_blockchain
      FROM public.bitcoin_utxo_reservations
     WHERE id = NEW.reservation_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'bitcoin sweep run % names reservation % which does not exist',
            NEW.id, NEW.reservation_id
            USING ERRCODE = '23503';
    END IF;
    IF reservation_purpose IS DISTINCT FROM 'consolidation' THEN
        RAISE EXCEPTION 'bitcoin sweep run % names a % reservation, not a consolidation',
            NEW.id, reservation_purpose
            USING ERRCODE = '23514';
    END IF;
    IF reservation_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'bitcoin sweep run % and its reservation disagree about the network',
            NEW.id
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_bitcoin_sweep_run_reservation() IS
    'Rule: a Bitcoin sweep run names an existing consolidation reservation of its own network. Mechanism: re-check '
    'only, before the insert or update. Without it: a consolidation could spend coins reserved for a payout, or '
    'another network''s.';

REVOKE ALL ON FUNCTION public.validate_bitcoin_sweep_run_reservation() FROM PUBLIC;

-- Rule: a Bitcoin sweep run names an existing consolidation reservation of its own network.
-- Mechanism: re-check only: BEFORE INSERT or UPDATE row trigger running validate_bitcoin_sweep_run_reservation.
-- Without it: a consolidation could spend coins reserved for a payout, or another network's.
CREATE OR REPLACE TRIGGER bitcoin_sweep_runs_validate_reservation BEFORE INSERT OR UPDATE ON public.bitcoin_sweep_runs FOR EACH ROW EXECUTE FUNCTION public.validate_bitcoin_sweep_run_reservation();
COMMENT ON TRIGGER bitcoin_sweep_runs_validate_reservation ON public.bitcoin_sweep_runs IS
    'Rule: a Bitcoin sweep run names an existing consolidation reservation of its own network. Mechanism: re-check '
    'only: BEFORE INSERT or UPDATE row trigger running validate_bitcoin_sweep_run_reservation. Without it: a '
    'consolidation could spend coins reserved for a payout, or another network''s.';
