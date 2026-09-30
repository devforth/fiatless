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

-- The fee a leg's re-inclusion charged, beside its original settlement, which stays as its first block charged it.
ALTER TABLE public.evm_sweep_canonical_reorg_cases
    ADD COLUMN reinclusion_fee_amount numeric,
    ADD COLUMN reinclusion_fee_posting_id uuid;

ALTER TABLE public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT evm_sweep_canonical_reorg_cases_reinclusion_fee_posting_id_fkey
        FOREIGN KEY (reinclusion_fee_posting_id) REFERENCES public.project_asset_postings(id) ON DELETE RESTRICT;

-- Written only as a re-inclusion ends the case; a case the door ended saw no re-inclusion.
ALTER TABLE public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT ck_evm_sweep_canonical_reorg_cases_reinclusion_fee CHECK (
        (reinclusion_fee_amount IS NULL AND reinclusion_fee_posting_id IS NULL) OR
        (reinclusion_fee_amount IS NOT NULL AND status = 'resolved' AND superseded_reason_code IS NULL
            AND (reinclusion_fee_amount)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])
            AND reinclusion_fee_amount >= (0)::numeric)
    );

COMMIT;
