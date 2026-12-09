-- Rule: a deposit gap incident opens open, keeps its wallet, asset and kind, is credited by the adjustment that
--   credits it as last compared, is superseded only by that credit's reversal, and is never deleted.
-- Mechanism: re-check only, on insert, update and delete.
-- Without it: a gap could be credited twice, or its evidence lost.
CREATE OR REPLACE FUNCTION public.guard_deposit_gap_incident() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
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
    IF OLD.status = 'credited' AND NEW.status = 'superseded' THEN
        IF to_jsonb(NEW) - 'status' - 'reversal_posting_id' IS DISTINCT FROM
           to_jsonb(OLD) - 'status' - 'reversal_posting_id' THEN
            RAISE EXCEPTION 'a superseded deposit gap keeps its credit as it was'
                USING ERRCODE = '55000';
        END IF;
        IF NOT EXISTS (
            SELECT 1 FROM public.ledger_postings AS posting
             WHERE posting.id = NEW.reversal_posting_id
               AND posting.reverses_posting_id = OLD.posting_id
               AND posting.source_type = 'reversal'
               AND posting.direction = 'debit'
               AND posting.amount = OLD.delta) THEN
            RAISE EXCEPTION 'a deposit gap is superseded only by the reversal of its credit'
                USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.status <> 'open' THEN
        RAISE EXCEPTION 'deposit gap incident % is already %', OLD.id, OLD.status
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status = 'superseded' THEN
        RAISE EXCEPTION 'only a credited deposit gap is superseded'
            USING ERRCODE = '55000';
    END IF;
    IF (NEW.id, NEW.blockchain_id, NEW.deposit_wallet_id, NEW.chain_asset_id, NEW.kind, NEW.detected_at)
       IS DISTINCT FROM (OLD.id, OLD.blockchain_id, OLD.deposit_wallet_id, OLD.chain_asset_id, OLD.kind, OLD.detected_at)
    THEN
        RAISE EXCEPTION 'a deposit gap incident keeps its wallet, asset and kind'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status = 'credited' THEN
        IF (NEW.position, NEW.block_hash, NEW.chain_balance, NEW.ledger_balance, NEW.delta)
           IS DISTINCT FROM (OLD.position, OLD.block_hash, OLD.chain_balance, OLD.ledger_balance, OLD.delta) THEN
            RAISE EXCEPTION 'a deposit gap is credited as it was last compared'
                USING ERRCODE = '55000';
        END IF;
        IF NOT EXISTS (
            SELECT 1 FROM public.ledger_postings AS posting
             WHERE posting.id = NEW.posting_id
               AND posting.blockchain_id = NEW.blockchain_id
               AND posting.chain_asset_id = NEW.chain_asset_id
               AND posting.source_type = 'operator_adjustment'
               AND posting.direction = 'credit'
               AND posting.amount = NEW.delta
               AND posting.audit_event_id = NEW.audit_event_id) THEN
            RAISE EXCEPTION 'a deposit gap credit must be the adjustment that credits its gap'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.guard_deposit_gap_incident() IS
    'Rule: a deposit gap incident opens open, keeps its wallet, asset and kind, is credited by the adjustment that '
    'credits it as last compared, is superseded only by that credit''s reversal, and is never deleted. Mechanism: '
    're-check only, on insert, update and delete. Without it: a gap could be credited twice, or its evidence lost.';

REVOKE ALL ON FUNCTION public.guard_deposit_gap_incident() FROM PUBLIC;

-- Rule: a deposit gap incident opens open, keeps its wallet, asset and kind, is credited by the adjustment that
--   credits it as last compared, is superseded only by that credit's reversal, and is never deleted.
-- Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running guard_deposit_gap_incident.
-- Without it: a gap could be credited twice, or its evidence lost.
CREATE OR REPLACE TRIGGER deposit_gap_incidents_guard BEFORE INSERT OR DELETE OR UPDATE ON public.deposit_gap_incidents FOR EACH ROW EXECUTE FUNCTION public.guard_deposit_gap_incident();
COMMENT ON TRIGGER deposit_gap_incidents_guard ON public.deposit_gap_incidents IS
    'Rule: a deposit gap incident opens open, keeps its wallet, asset and kind, is credited by the adjustment that '
    'credits it as last compared, is superseded only by that credit''s reversal, and is never deleted. Mechanism: '
    're-check only: BEFORE INSERT or DELETE or UPDATE row trigger running guard_deposit_gap_incident. Without it: a'
    ' gap could be credited twice, or its evidence lost.';
