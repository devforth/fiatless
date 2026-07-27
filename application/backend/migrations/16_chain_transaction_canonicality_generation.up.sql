BEGIN;

-- Block hashes can legitimately recur across fork oscillations. A timestamp or
-- block coordinate is therefore not a sufficient exactly-once event identity.
-- PostgreSQL owns this monotonic occurrence number so every writer observes
-- the same transaction-global canonicality sequence.
ALTER TABLE chain_transactions
    ADD COLUMN canonicality_generation BIGINT NOT NULL DEFAULT 0
        CHECK (canonicality_generation >= 0);

CREATE FUNCTION assign_chain_transaction_canonicality_generation()
RETURNS trigger
LANGUAGE plpgsql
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

CREATE TRIGGER chain_transactions_canonicality_generation_guard
BEFORE INSERT OR UPDATE OF state, canonicality_generation ON chain_transactions
FOR EACH ROW EXECUTE FUNCTION assign_chain_transaction_canonicality_generation();

COMMENT ON COLUMN chain_transactions.canonicality_generation IS
    'Database-owned count of transitions into confirmed or reverted; used for transaction-global exactly-once canonicality events even when block hashes repeat.';

COMMIT;
