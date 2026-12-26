-- Rule: a deposit gap incident opens open, keeps its wallet, asset and kind, is credited by the adjustment that
--   credits it as last compared, not to the treasury, is superseded only by that credit's reversal, and is never
--   deleted.
-- Mechanism: re-check only, on insert, update and delete.
-- Without it: a gap could be credited twice, or its evidence lost.
CREATE OR REPLACE FUNCTION public.guard_deposit_gap_incident() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    written text[];
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'deposit gap incidents are evidence and are never deleted'
            USING ERRCODE = '55000';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'open' THEN
            RAISE EXCEPTION 'a deposit gap incident opens open'
                USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.status <> 'open' AND (OLD.status, NEW.status) <> ('credited', 'superseded') THEN
        RAISE EXCEPTION 'deposit gap incident % is already %', OLD.id, OLD.status
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'open' AND NEW.status = 'superseded' THEN
        RAISE EXCEPTION 'only a credited deposit gap is superseded'
            USING ERRCODE = '55000';
    END IF;
    -- A reversal writes its link alone, a credit its evidence, and a comparison the reading too.
    written := CASE WHEN NEW.status = 'superseded' THEN '{status,reversal_posting_id}'
        ELSE '{status,last_seen_at,closed_at,posting_id,audit_event_id,console_audit_event_id,credited_by,'
             'credit_reason,credit_tx_hash,reversal_posting_id}' END;
    IF NEW.status NOT IN ('credited', 'superseded') THEN
        written := written || '{position,block_hash,chain_balance,ledger_balance,delta}';
    END IF;
    IF to_jsonb(NEW) - written IS DISTINCT FROM to_jsonb(OLD) - written THEN
        RAISE EXCEPTION 'a deposit gap incident keeps its wallet, asset and kind, a credited one its reading too, a superseded one its credit too'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status = 'superseded' AND NOT EXISTS (
        SELECT 1 FROM public.ledger_postings AS posting
         WHERE posting.id = NEW.reversal_posting_id
           AND posting.reverses_posting_id = OLD.posting_id
           AND posting.source_type = 'reversal'
           AND posting.direction = 'debit'
           AND posting.amount = OLD.delta) THEN
        RAISE EXCEPTION 'a deposit gap is superseded only by the reversal of its credit'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'credited' AND NOT EXISTS (
        SELECT 1 FROM public.ledger_postings AS posting
         WHERE posting.id = NEW.posting_id
           AND posting.blockchain_id = NEW.blockchain_id
           AND posting.chain_asset_id = NEW.chain_asset_id
           AND posting.source_type = 'operator_adjustment'
           AND posting.direction = 'credit'
           AND posting.amount = NEW.delta
           AND NOT posting.at_treasury
           AND posting.audit_event_id = NEW.audit_event_id) THEN
        RAISE EXCEPTION 'a deposit gap credit must be the adjustment that credits its gap'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.guard_deposit_gap_incident() IS
    'Rule: a deposit gap incident opens open, keeps its wallet, asset and kind, is credited by the adjustment that '
    'credits it as last compared, not to the treasury, is superseded only by that credit''s reversal, and is never '
    'deleted. Mechanism: re-check only, on insert, update and delete. Without it: a gap could be credited twice, or '
    'its evidence lost.';

REVOKE ALL ON FUNCTION public.guard_deposit_gap_incident() FROM PUBLIC;

-- Rule: a deposit gap incident opens open, keeps its wallet, asset and kind, is credited by the adjustment that
--   credits it as last compared, not to the treasury, is superseded only by that credit's reversal, and is never
--   deleted.
-- Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running guard_deposit_gap_incident.
-- Without it: a gap could be credited twice, or its evidence lost.
CREATE OR REPLACE TRIGGER deposit_gap_incidents_guard BEFORE INSERT OR DELETE OR UPDATE ON public.deposit_gap_incidents FOR EACH ROW EXECUTE FUNCTION public.guard_deposit_gap_incident();
COMMENT ON TRIGGER deposit_gap_incidents_guard ON public.deposit_gap_incidents IS
    'Rule: a deposit gap incident opens open, keeps its wallet, asset and kind, is credited by the adjustment that '
    'credits it as last compared, not to the treasury, is superseded only by that credit''s reversal, and is never '
    'deleted. Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running '
    'guard_deposit_gap_incident. Without it: a gap could be credited twice, or its evidence lost.';
