-- Rule: a Bitcoin sweep intent signs over its run's active consolidation reservation on the same network and spends
--   all of it.
-- Mechanism: re-check only, before the insert.
-- Without it: a consolidation could leave reserved coins unspent and held forever, or spend coins it never
--   reserved.
CREATE OR REPLACE FUNCTION public.validate_new_bitcoin_sweep_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
          FROM public.bitcoin_sweep_runs AS run
          JOIN public.bitcoin_utxo_reservations AS reservation ON reservation.id = run.reservation_id
         WHERE run.id = NEW.run_id
           AND run.reservation_id = NEW.reservation_id
           AND run.blockchain_id = NEW.blockchain_id
           AND reservation.status = 'active'
           AND reservation.purpose = 'consolidation'
           AND reservation.input_count = NEW.input_count
           AND reservation.reserved_amount_sat = NEW.input_total_sat
    ) THEN
        RAISE EXCEPTION 'a Bitcoin sweep spends exactly the coins its run''s consolidation reservation holds'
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
