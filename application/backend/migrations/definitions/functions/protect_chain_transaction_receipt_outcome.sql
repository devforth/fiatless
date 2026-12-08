-- Rule: a chain transaction's known receipt outcome never changes.
-- Mechanism: re-check only, before an update of succeeded.
-- Without it: a failed payout could later read as successful, or the reverse.
CREATE OR REPLACE FUNCTION public.protect_chain_transaction_receipt_outcome() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF OLD.succeeded IS NOT NULL AND
       NEW.succeeded IS DISTINCT FROM OLD.succeeded AND
       NOT (OLD.state = 'reverted' AND NEW.state = 'detected' AND
            NEW.succeeded IS NOT NULL AND NEW.inclusion_block_hash IS NOT NULL) THEN
        RAISE EXCEPTION 'known chain transaction receipt outcome is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_chain_transaction_receipt_outcome() IS
    'Rule: a chain transaction''s known receipt outcome never changes. Mechanism: re-check only, before an update '
    'of succeeded. Without it: a failed payout could later read as successful, or the reverse.';

REVOKE ALL ON FUNCTION public.protect_chain_transaction_receipt_outcome() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_chain_transaction_receipt_outcome() TO fiatless_runtime;
