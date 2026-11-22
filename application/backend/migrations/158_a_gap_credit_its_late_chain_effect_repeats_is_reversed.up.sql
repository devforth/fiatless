BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- A credited gap whose movement a chain effect later posts too is superseded: it keeps its credit and links the
-- reversal of it, so the ledger counts the movement once, as the effect. Every reader of credited gaps then counts
-- the effect in its place.
ALTER TABLE public.deposit_gap_incidents ADD COLUMN reversal_posting_id uuid;

ALTER TABLE public.deposit_gap_incidents
    ADD CONSTRAINT fk_deposit_gap_incidents_reversal
        FOREIGN KEY (reversal_posting_id) REFERENCES public.project_asset_postings (id),
    ADD CONSTRAINT uq_deposit_gap_incidents_reversal UNIQUE (reversal_posting_id),
    DROP CONSTRAINT ck_deposit_gap_incidents_status,
    ADD CONSTRAINT ck_deposit_gap_incidents_status CHECK (status IN ('open', 'credited', 'resolved', 'superseded')),
    DROP CONSTRAINT ck_deposit_gap_incidents_credit,
    ADD CONSTRAINT ck_deposit_gap_incidents_credit CHECK (
        (status IN ('credited', 'superseded')) = (posting_id IS NOT NULL)
        AND (posting_id IS NULL) = (audit_event_id IS NULL)
        AND (posting_id IS NULL) = (console_audit_event_id IS NULL)
        AND (posting_id IS NULL) = (credited_by IS NULL)
        AND (posting_id IS NULL) = (credit_reason IS NULL)
        AND (credit_tx_hash IS NULL OR posting_id IS NOT NULL)
        AND (status NOT IN ('credited', 'superseded') OR kind = 'deposit_gap')
        AND (credited_by IS NULL OR btrim(credited_by) <> '')
        AND (credit_reason IS NULL OR btrim(credit_reason) <> '')
        AND (credit_tx_hash IS NULL OR btrim(credit_tx_hash) <> '')),
    ADD CONSTRAINT ck_deposit_gap_incidents_superseded CHECK ((status = 'superseded') = (reversal_posting_id IS NOT NULL));

-- The live function's text with two arms: a credited gap goes to superseded once, by the reversal of its own credit, and
-- only a credited gap does.
CREATE OR REPLACE FUNCTION public.guard_deposit_gap_incident()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog'
AS $function$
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
            SELECT 1 FROM public.project_asset_postings AS posting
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
            SELECT 1 FROM public.project_asset_postings AS posting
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
$function$;

COMMIT;
