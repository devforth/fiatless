-- Rule: a Bitcoin UTXO ingestion cursor keeps its identity and never moves back.
-- Mechanism: re-check only, before the update.
-- Without it: coin ingestion could re-read and double count coins.
CREATE OR REPLACE FUNCTION public.protect_bitcoin_utxo_cursor() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id THEN
        RAISE EXCEPTION 'bitcoin UTXO ingestion cursor identity is immutable'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.next_position < OLD.next_position THEN
        RAISE EXCEPTION
            'bitcoin UTXO ingestion cursor cannot move backwards, % -> %',
            OLD.next_position, NEW.next_position
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_bitcoin_utxo_cursor() IS
    'Rule: a Bitcoin UTXO ingestion cursor keeps its identity and never moves back. Mechanism: re-check only, '
    'before the update. Without it: coin ingestion could re-read and double count coins.';

REVOKE ALL ON FUNCTION public.protect_bitcoin_utxo_cursor() FROM PUBLIC;

-- Rule: a Bitcoin UTXO ingestion cursor keeps its identity and never moves back.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_bitcoin_utxo_cursor.
-- Without it: coin ingestion could re-read and double count coins.
CREATE OR REPLACE TRIGGER bitcoin_utxo_ingestion_cursors_protect BEFORE UPDATE ON public.bitcoin_utxo_ingestion_cursors FOR EACH ROW EXECUTE FUNCTION public.protect_bitcoin_utxo_cursor();
COMMENT ON TRIGGER bitcoin_utxo_ingestion_cursors_protect ON public.bitcoin_utxo_ingestion_cursors IS
    'Rule: a Bitcoin UTXO ingestion cursor keeps its identity and never moves back. Mechanism: re-check only: '
    'BEFORE UPDATE row trigger running protect_bitcoin_utxo_cursor. Without it: coin ingestion could re-read and '
    'double count coins.';
