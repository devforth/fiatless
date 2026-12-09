-- Rule: a Bitcoin sweep intent signs over its run's active consolidation reservation on the same network and spends
--   all of it.
-- Mechanism: re-check only, before the insert.
-- Without it: a consolidation could leave reserved coins unspent and held forever, or spend coins it never
--   reserved.
CREATE OR REPLACE FUNCTION public.validate_new_bitcoin_sweep_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    run_reservation UUID;
    run_blockchain UUID;
    reserved_sat BIGINT;
    reserved_inputs INTEGER;
    reservation_status TEXT;
BEGIN
    SELECT reservation_id, blockchain_id
      INTO run_reservation, run_blockchain
      FROM public.bitcoin_sweep_runs
     WHERE id = NEW.run_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'bitcoin sweep intent names run % which does not exist', NEW.run_id
            USING ERRCODE = '23503';
    END IF;
    IF run_reservation IS DISTINCT FROM NEW.reservation_id THEN
        RAISE EXCEPTION 'bitcoin sweep intent reserves % but its run holds %',
            NEW.reservation_id, run_reservation
            USING ERRCODE = '23514';
    END IF;
    IF run_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'bitcoin sweep intent and its run disagree about the network'
            USING ERRCODE = '23514';
    END IF;

    SELECT reserved_amount_sat, input_count, status
      INTO reserved_sat, reserved_inputs, reservation_status
      FROM public.bitcoin_utxo_reservations
     WHERE id = NEW.reservation_id;
    IF reservation_status IS DISTINCT FROM 'active' THEN
        RAISE EXCEPTION 'bitcoin sweep intent signs over a % reservation', reservation_status
            USING ERRCODE = '23514';
    END IF;
    -- The transaction must spend the reservation ENTIRELY. A consolidation that
    -- quietly left some reserved coins unspent would hold them out of the
    -- selectable set forever while claiming to have swept them.
    IF NEW.input_total_sat IS DISTINCT FROM reserved_sat OR
       NEW.input_count IS DISTINCT FROM reserved_inputs THEN
        RAISE EXCEPTION
            'bitcoin sweep intent spends % sat over % inputs but reservation % holds % sat over % inputs',
            NEW.input_total_sat, NEW.input_count, NEW.reservation_id,
            reserved_sat, reserved_inputs
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_bitcoin_sweep_intent() IS
    'Rule: a Bitcoin sweep intent signs over its run''s active consolidation reservation on the same network and '
    'spends all of it. Mechanism: re-check only, before the insert. Without it: a consolidation could leave '
    'reserved coins unspent and held forever, or spend coins it never reserved.';

REVOKE ALL ON FUNCTION public.validate_new_bitcoin_sweep_intent() FROM PUBLIC;

-- Rule: a Bitcoin sweep intent signs over its run's active consolidation reservation on the same network and spends
--   all of it.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_new_bitcoin_sweep_intent.
-- Without it: a consolidation could leave reserved coins unspent and held forever, or spend coins it never
--   reserved.
CREATE OR REPLACE TRIGGER bitcoin_sweep_intents_validate BEFORE INSERT ON public.bitcoin_sweep_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_bitcoin_sweep_intent();
COMMENT ON TRIGGER bitcoin_sweep_intents_validate ON public.bitcoin_sweep_intents IS
    'Rule: a Bitcoin sweep intent signs over its run''s active consolidation reservation on the same network and '
    'spends all of it. Mechanism: re-check only: BEFORE INSERT row trigger running '
    'validate_new_bitcoin_sweep_intent. Without it: a consolidation could leave reserved coins unspent and held '
    'forever, or spend coins it never reserved.';
