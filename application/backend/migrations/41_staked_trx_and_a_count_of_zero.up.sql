BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 41 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 41 -- staked money shown apart, and a Count of zero. A reading may carry what the treasury holds staked:
-- display only, never in the gap or the evaluation. A Count of zero credits nothing and records no audit event of
-- its own; it pins its position and opens the gate where the ledger already counts all the treasury holds.

ALTER TABLE public.treasury_custody
    ADD COLUMN staked_balance numeric,
    ADD CONSTRAINT ck_treasury_custody_staked CHECK (
        staked_balance IS NULL OR (staked_balance >= 0 AND staked_balance::text NOT IN ('NaN', 'Infinity')));

ALTER TABLE public.treasury_counts
    ALTER COLUMN posting_id DROP NOT NULL,
    ALTER COLUMN audit_event_id DROP NOT NULL,
    DROP CONSTRAINT ck_treasury_counts_amounts,
    ADD CONSTRAINT ck_treasury_counts_amounts CHECK (
        treasury_custody >= 0 AND treasury_custody::text NOT IN ('NaN', 'Infinity')
        AND counted::text NOT IN ('NaN', 'Infinity', '-Infinity')
        AND gap = treasury_custody - counted
        AND (gap > 0 OR (gap = 0 AND posting_id IS NULL AND audit_event_id IS NULL)));

CREATE OR REPLACE FUNCTION public.validate_treasury_count() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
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
        SELECT 1 FROM public.project_asset_postings AS posting
         WHERE posting.id = NEW.posting_id
           AND posting.blockchain_id = NEW.blockchain_id
           AND posting.chain_asset_id = NEW.chain_asset_id
           AND posting.source_type = 'operator_adjustment'
           AND posting.direction = 'credit'
           AND posting.amount = NEW.gap
           AND posting.audit_event_id = NEW.audit_event_id) THEN
        RAISE EXCEPTION 'a treasury count must be the adjustment that credits its gap'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMIT;
