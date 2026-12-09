-- Rule: a reconciliation case opens pending and unclaimed, matching its signed intent.
-- Mechanism: re-check only, before the insert.
-- Without it: a case could start claimed by a worker that never ran it, or for the wrong send.
CREATE OR REPLACE FUNCTION public.validate_new_outbound_reconciliation_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
BEGIN
    IF NEW.status <> 'pending' OR NEW.attempt_count <> 0 OR NEW.lease_fencing_token <> 0 THEN
        RAISE EXCEPTION 'new outbound reconciliation case must start pending and unclaimed'
            USING ERRCODE = '23514';
    END IF;
    PERFORM 1
      FROM public.signed_transaction_intents
     WHERE id = NEW.signed_transaction_intent_id
       AND withdrawal_id = NEW.withdrawal_id
       AND blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'outbound reconciliation case must match its signed transaction intent'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_outbound_reconciliation_case() IS
    'Rule: a reconciliation case opens pending and unclaimed, matching its signed intent. Mechanism: re-check only,'
    ' before the insert. Without it: a case could start claimed by a worker that never ran it, or for the wrong '
    'send.';

REVOKE ALL ON FUNCTION public.validate_new_outbound_reconciliation_case() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_new_outbound_reconciliation_case() TO fiatless_runtime;

-- Rule: a reconciliation case opens pending and unclaimed, matching its signed intent.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_new_outbound_reconciliation_case.
-- Without it: a case could start claimed by a worker that never ran it, or for the wrong send.
CREATE OR REPLACE TRIGGER outbound_reconciliation_cases_insert_guard BEFORE INSERT ON public.outbound_reconciliation_cases FOR EACH ROW EXECUTE FUNCTION public.validate_new_outbound_reconciliation_case();
COMMENT ON TRIGGER outbound_reconciliation_cases_insert_guard ON public.outbound_reconciliation_cases IS
    'Rule: a reconciliation case opens pending and unclaimed, matching its signed intent. Mechanism: re-check only:'
    ' BEFORE INSERT row trigger running validate_new_outbound_reconciliation_case. Without it: a case could start '
    'claimed by a worker that never ran it, or for the wrong send.';
