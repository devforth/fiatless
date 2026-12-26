-- Rule: a treasury count is evidence: it never changes, sits above the pin, and is the adjustment that credits its
--   gap to the treasury.
-- Mechanism: re-check only, on insert, update and delete.
-- Without it: a custody gap could be counted twice, or its count rewritten.
CREATE OR REPLACE FUNCTION public.validate_treasury_count() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'treasury counts are evidence and never change'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (
        SELECT 1 FROM public.treasury_counts AS earlier
         WHERE earlier.blockchain_id = NEW.blockchain_id
           AND earlier.chain_asset_id = NEW.chain_asset_id
           AND earlier.position >= NEW.position) THEN
        RAISE EXCEPTION 'a treasury count at position % is not above the pin', NEW.position
            USING ERRCODE = '55000';
    END IF;
    -- A Count of zero credits nothing; ck_treasury_counts_amounts keeps it without an adjustment.
    IF NEW.gap > 0 AND NOT EXISTS (
        SELECT 1 FROM public.ledger_postings AS posting
         WHERE posting.id = NEW.posting_id
           AND posting.blockchain_id = NEW.blockchain_id
           AND posting.chain_asset_id = NEW.chain_asset_id
           AND posting.source_type = 'operator_adjustment'
           AND posting.direction = 'credit'
           AND posting.amount = NEW.gap
           AND posting.at_treasury
           AND posting.audit_event_id = NEW.audit_event_id) THEN
        RAISE EXCEPTION 'a treasury count must be the adjustment that credits its gap'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_treasury_count() IS
    'Rule: a treasury count is evidence: it never changes, sits above the pin, and is the adjustment that credits '
    'its gap to the treasury. Mechanism: re-check only, on insert, update and delete. Without it: a custody gap '
    'could be counted twice, or its count rewritten.';

REVOKE ALL ON FUNCTION public.validate_treasury_count() FROM PUBLIC;

-- Rule: a treasury count is evidence: it never changes, sits above the pin, and is the adjustment that credits its
--   gap to the treasury.
-- Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running validate_treasury_count.
-- Without it: a custody gap could be counted twice, or its count rewritten.
CREATE OR REPLACE TRIGGER treasury_counts_guard BEFORE INSERT OR DELETE OR UPDATE ON public.treasury_counts FOR EACH ROW EXECUTE FUNCTION public.validate_treasury_count();
COMMENT ON TRIGGER treasury_counts_guard ON public.treasury_counts IS
    'Rule: a treasury count is evidence: it never changes, sits above the pin, and is the adjustment that credits '
    'its gap to the treasury. Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running '
    'validate_treasury_count. Without it: a custody gap could be counted twice, or its count rewritten.';
