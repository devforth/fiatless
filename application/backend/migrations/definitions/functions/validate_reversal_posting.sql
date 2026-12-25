-- Rule: a reversal posting inverts exactly one earlier posting of its account, amount for amount.
-- Mechanism: re-check only, deferred to commit: reads the reversed posting as the ledger guard dispatches.
-- Without it: a reversal could move a balance by more or less than what it undoes.
CREATE OR REPLACE FUNCTION public.validate_reversal_posting(posting public.ledger_postings) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    reversed_amount numeric;
    inverse_direction text;
BEGIN
    SELECT original.amount,
           CASE WHEN original.direction = 'credit' THEN 'debit' ELSE 'credit' END
      INTO reversed_amount, inverse_direction
      FROM public.ledger_postings AS original
     WHERE original.id = posting.reverses_posting_id
       AND original.ledger_account_id = posting.ledger_account_id;
    -- NULL, which differs from any amount, when the account holds no such posting.
    IF reversed_amount IS DISTINCT FROM posting.amount OR inverse_direction IS DISTINCT FROM posting.direction THEN
        RAISE EXCEPTION 'reversal must exactly invert one posting of its account'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

COMMENT ON FUNCTION public.validate_reversal_posting(posting public.ledger_postings) IS
    'Rule: a reversal posting inverts exactly one earlier posting of its account, amount for amount. Mechanism: '
    're-check only, deferred to commit: reads the reversed posting as the ledger guard dispatches. Without it: a '
    'reversal could move a balance by more or less than what it undoes.';

REVOKE ALL ON FUNCTION public.validate_reversal_posting(posting public.ledger_postings) FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_reversal_posting(posting public.ledger_postings) TO fiatless_runtime;
