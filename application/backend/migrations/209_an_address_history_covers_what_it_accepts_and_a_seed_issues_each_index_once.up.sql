BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 209 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- A job's asset is one its address accepts, and an address made for every asset requests none: the trigger
-- history_backfill_job_assets_validate_accepted holds the rule from here.
ALTER TABLE public.history_backfill_job_assets DROP CONSTRAINT fk_history_job_assets_requested_snapshot;

-- Networks bound to one seed and path derive one address at an index, so they keep one counter: the highest any of
-- them issued, which each starts from.
WITH highest AS (
    SELECT binding.main_address, binding.main_derivation_path, max(meta.last_index) AS last_index
      FROM public.wallet_meta AS meta
      JOIN public.chain_signer_bindings AS binding ON binding.blockchain_id = meta.blockchain_id
     GROUP BY binding.main_address, binding.main_derivation_path
)
UPDATE public.wallet_meta AS meta
   SET last_index = highest.last_index
  FROM public.chain_signer_bindings AS binding
  JOIN highest ON highest.main_address = binding.main_address
              AND highest.main_derivation_path = binding.main_derivation_path
 WHERE binding.blockchain_id = meta.blockchain_id
   AND meta.last_index < highest.last_index;

-- fiatless migrate's record of the definitions it applied, made here on a fresh install as the runner makes it: the
-- api compares it with the definitions it ships.
CREATE TABLE IF NOT EXISTS public.schema_definitions (
	name text PRIMARY KEY,
	checksum text NOT NULL,
	applied_at timestamptz NOT NULL DEFAULT now()
);
GRANT SELECT ON public.schema_definitions TO fiatless_runtime;

COMMIT;
