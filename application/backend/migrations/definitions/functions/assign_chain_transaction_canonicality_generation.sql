-- Rule: a chain transaction's canonicality generation starts at zero and is the database's: it moves by one each
--   time the transaction becomes confirmed or reverted.
-- Mechanism: stamp: writes the generation on the row before it is written.
-- Without it: a decision made on a transaction's old canonicality could not be told from one made on its new one.
CREATE OR REPLACE FUNCTION public.assign_chain_transaction_canonicality_generation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.canonicality_generation <> 0 THEN
            RAISE EXCEPTION 'new chain transaction canonicality generation must start at zero'
                USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;

    IF NEW.canonicality_generation IS DISTINCT FROM OLD.canonicality_generation THEN
        RAISE EXCEPTION 'chain transaction canonicality generation is database-owned'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.state IS DISTINCT FROM OLD.state AND NEW.state IN ('confirmed', 'reverted') THEN
        IF OLD.canonicality_generation = 9223372036854775807 THEN
            RAISE EXCEPTION 'chain transaction canonicality generation exhausted'
                USING ERRCODE = '22003';
        END IF;
        NEW.canonicality_generation := OLD.canonicality_generation + 1;
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.assign_chain_transaction_canonicality_generation() IS
    'Rule: a chain transaction''s canonicality generation starts at zero and is the database''s: it moves by one '
    'each time the transaction becomes confirmed or reverted. Mechanism: stamp: writes the generation on the row '
    'before it is written. Without it: a decision made on a transaction''s old canonicality could not be told from '
    'one made on its new one.';

REVOKE ALL ON FUNCTION public.assign_chain_transaction_canonicality_generation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.assign_chain_transaction_canonicality_generation() TO fiatless_runtime;

-- Rule: a chain transaction's canonicality generation starts at zero and is the database's: it moves by one each
--   time the transaction becomes confirmed or reverted.
-- Mechanism: stamp: BEFORE INSERT or UPDATE OF state, canonicality_generation row trigger running
--   assign_chain_transaction_canonicality_generation.
-- Without it: a decision made on a transaction's old canonicality could not be told from one made on its new one.
CREATE OR REPLACE TRIGGER chain_transactions_assign_canonicality_generation BEFORE INSERT OR UPDATE OF state, canonicality_generation ON public.chain_transactions FOR EACH ROW EXECUTE FUNCTION public.assign_chain_transaction_canonicality_generation();
COMMENT ON TRIGGER chain_transactions_assign_canonicality_generation ON public.chain_transactions IS
    'Rule: a chain transaction''s canonicality generation starts at zero and is the database''s: it moves by one '
    'each time the transaction becomes confirmed or reverted. Mechanism: stamp: BEFORE INSERT or UPDATE OF state, '
    'canonicality_generation row trigger running assign_chain_transaction_canonicality_generation. Without it: a '
    'decision made on a transaction''s old canonicality could not be told from one made on its new one.';
