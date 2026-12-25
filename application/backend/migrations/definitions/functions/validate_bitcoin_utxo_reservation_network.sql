-- Rule: a Bitcoin coin is reserved only by an existing, active reservation of its own network.
-- Mechanism: row lock (shared) on the reservation, before the coin is written.
-- Without it: a signer could select a coin of another network, or one a finished reservation holds forever.
CREATE OR REPLACE FUNCTION public.validate_bitcoin_utxo_reservation_network() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
          FROM public.bitcoin_utxo_reservations AS reservation
         WHERE reservation.id = NEW.reserved_by_reservation_id
           AND reservation.blockchain_id = NEW.blockchain_id
           AND reservation.status = 'active'
           FOR SHARE
    ) THEN
        RAISE EXCEPTION 'a Bitcoin coin needs an active reservation of its network, not a consumed or released reservation'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_bitcoin_utxo_reservation_network() IS
    'Rule: a Bitcoin coin is reserved only by an existing, active reservation of its own network. Mechanism: row '
    'lock (shared) on the reservation, before the coin is written. Without it: a signer could select a coin of '
    'another network, or one a finished reservation holds forever.';

REVOKE ALL ON FUNCTION public.validate_bitcoin_utxo_reservation_network() FROM PUBLIC;

-- Rule: a Bitcoin coin is reserved only by an existing, active reservation of its own network.
-- Mechanism: row lock: BEFORE INSERT or UPDATE row trigger, when ((new.reserved_by_reservation_id IS NOT NULL)),
--   running validate_bitcoin_utxo_reservation_network: a block's thousands of new coins do not run it.
-- Without it: a signer could select a coin of another network, or one a finished reservation holds forever.
CREATE OR REPLACE TRIGGER bitcoin_utxos_validate_reservation_network BEFORE INSERT OR UPDATE ON public.bitcoin_utxos FOR EACH ROW WHEN ((new.reserved_by_reservation_id IS NOT NULL)) EXECUTE FUNCTION public.validate_bitcoin_utxo_reservation_network();
COMMENT ON TRIGGER bitcoin_utxos_validate_reservation_network ON public.bitcoin_utxos IS
    'Rule: a Bitcoin coin is reserved only by an existing, active reservation of its own network. Mechanism: row '
    'lock: BEFORE INSERT or UPDATE row trigger, when ((new.reserved_by_reservation_id IS NOT NULL)), running '
    'validate_bitcoin_utxo_reservation_network: a block''s thousands of new coins do not run it. Without it: a '
    'signer could select a coin of another network, or one a finished reservation holds forever.';
