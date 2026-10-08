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

-- A refused asset reads payable 0 until a payout of it passes; a row of its own, as no custody reading may exist yet.
CREATE TABLE public.treasury_transfer_refusals (
    blockchain_id uuid NOT NULL REFERENCES public.blockchains(id),
    chain_asset_id uuid NOT NULL,
    refused_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT treasury_transfer_refusals_pkey PRIMARY KEY (blockchain_id, chain_asset_id),
    CONSTRAINT fk_treasury_transfer_refusals_asset
        FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets (id, blockchain_id)
);

ALTER TABLE public.treasury_transfer_refusals OWNER TO fiatless_schema_owner;

INSERT INTO public.treasury_transfer_refusals (blockchain_id, chain_asset_id, refused_at)
SELECT blockchain_id, chain_asset_id, transfer_refused_at
  FROM public.treasury_custody
 WHERE transfer_refused_at IS NOT NULL;

ALTER TABLE public.treasury_custody DROP COLUMN transfer_refused_at;

GRANT SELECT, INSERT, UPDATE, DELETE ON public.treasury_transfer_refusals TO fiatless_runtime;

COMMIT;
