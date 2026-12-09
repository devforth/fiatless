-- Rule: a Bitcoin coin is reserved only by an existing, active reservation of its own network.
-- Mechanism: row lock (shared) on the reservation, before the coin is written.
-- Without it: a signer could select a coin of another network, or one a finished reservation holds forever.
CREATE OR REPLACE FUNCTION public.validate_bitcoin_utxo_reservation_network() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    reservation_network UUID;
    reservation_status TEXT;
BEGIN
    IF NEW.reserved_by_reservation_id IS NULL THEN
        RETURN NEW;
    END IF;
    SELECT reservation.blockchain_id, reservation.status
      INTO reservation_network, reservation_status
      FROM public.bitcoin_utxo_reservations AS reservation
     WHERE reservation.id = NEW.reserved_by_reservation_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'bitcoin UTXO references a reservation that does not exist'
            USING ERRCODE = '23503';
    END IF;
    -- A coin reserved by another network's reservation would be selected by a
    -- signer holding the wrong chain's keys.
    IF reservation_network IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'bitcoin UTXO and its reservation are on different networks'
            USING ERRCODE = '23514';
    END IF;
    -- Pointing at a terminal reservation would make the coin permanently
    -- unavailable: nothing releases a reservation that is already terminal.
    IF reservation_status <> 'active' THEN
        RAISE EXCEPTION 'bitcoin UTXO cannot be reserved by a % reservation',
            reservation_status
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
-- Mechanism: row lock: BEFORE INSERT or UPDATE row trigger running validate_bitcoin_utxo_reservation_network.
-- Without it: a signer could select a coin of another network, or one a finished reservation holds forever.
CREATE OR REPLACE TRIGGER bitcoin_utxos_validate_reservation_network BEFORE INSERT OR UPDATE ON public.bitcoin_utxos FOR EACH ROW EXECUTE FUNCTION public.validate_bitcoin_utxo_reservation_network();
COMMENT ON TRIGGER bitcoin_utxos_validate_reservation_network ON public.bitcoin_utxos IS
    'Rule: a Bitcoin coin is reserved only by an existing, active reservation of its own network. Mechanism: row '
    'lock: BEFORE INSERT or UPDATE row trigger running validate_bitcoin_utxo_reservation_network. Without it: a '
    'signer could select a coin of another network, or one a finished reservation holds forever.';
