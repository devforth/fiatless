-- Rule: every ledger posting matches the source it names: a canonical confirmed chain effect, a confirmed payout's
--   settlement, an audited operator adjustment, or the exact inverse of an earlier posting.
-- Mechanism: re-check only, deferred to commit: the constraint trigger hands each new posting to its source's
--   function, which reads and refuses; none takes a lock.
-- Without it: a balance could move with no chain effect, payout or audited decision behind it.
CREATE OR REPLACE FUNCTION public.validate_ledger_posting_reference() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    CASE NEW.source_type
    WHEN 'chain_effect' THEN
        PERFORM public.validate_chain_effect_posting(NEW);
    WHEN 'withdrawal_settlement' THEN
        PERFORM public.validate_withdrawal_settlement_posting(NEW);
    WHEN 'operator_adjustment' THEN
        PERFORM 1
          FROM public.audit_events AS audit
         WHERE audit.id = NEW.audit_event_id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'operator adjustment requires an audit event'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'reversal' THEN
        PERFORM public.validate_reversal_posting(NEW);
    ELSE
        RAISE EXCEPTION 'unsupported ledger posting source %', NEW.source_type
            USING ERRCODE = '23514';
    END CASE;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_ledger_posting_reference() IS
    'Rule: every ledger posting matches the source it names: a canonical confirmed chain effect, a confirmed '
    'payout''s settlement, an audited operator adjustment, or the exact inverse of an earlier posting. Mechanism: '
    're-check only, deferred to commit: the constraint trigger hands each new posting to its source''s function, '
    'which reads and refuses; none takes a lock. Without it: a balance could move with no chain effect, payout or '
    'audited decision behind it.';

REVOKE ALL ON FUNCTION public.validate_ledger_posting_reference() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_ledger_posting_reference() TO fiatless_runtime;

-- Rule: every ledger posting matches the source it names: a canonical confirmed chain effect, a confirmed payout's
--   settlement, an audited operator adjustment, or the exact inverse of an earlier posting.
-- Mechanism: re-check only: AFTER INSERT row trigger, deferred to commit, running
--   validate_ledger_posting_reference.
-- Without it: a balance could move with no chain effect, payout or audited decision behind it.
DROP TRIGGER IF EXISTS ledger_postings_reference_guard ON public.ledger_postings;
CREATE CONSTRAINT TRIGGER ledger_postings_reference_guard AFTER INSERT ON public.ledger_postings DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_ledger_posting_reference();
COMMENT ON TRIGGER ledger_postings_reference_guard ON public.ledger_postings IS
    'Rule: every ledger posting matches the source it names: a canonical confirmed chain effect, a confirmed '
    'payout''s settlement, an audited operator adjustment, or the exact inverse of an earlier posting. Mechanism: '
    're-check only: AFTER INSERT row trigger, deferred to commit, running validate_ledger_posting_reference. '
    'Without it: a balance could move with no chain effect, payout or audited decision behind it.';
