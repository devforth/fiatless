BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 214 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- What a Tron or EVM payout lane last read of its treasury, per network and asset, in the asset's units: the largest
-- payout the treasury can fund and the largest the ledger covers, each net of holds and the fee. The lane writes one row
-- per asset each cycle instead of a reason on every payout it holds back; readers name the wait from the amount.
CREATE TABLE public.treasury_payout_headroom (
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    fundable numeric NOT NULL,
    covered numeric NOT NULL,
    read_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT treasury_payout_headroom_pkey PRIMARY KEY (blockchain_id, chain_asset_id),
    CONSTRAINT ck_treasury_payout_headroom_amounts CHECK (
        fundable >= (0)::numeric AND covered >= (0)::numeric
        AND fundable <> ALL (ARRAY['NaN'::numeric, 'Infinity'::numeric])
        AND covered <> ALL (ARRAY['NaN'::numeric, 'Infinity'::numeric])
    ),
    CONSTRAINT ck_treasury_payout_headroom_read_at_finite CHECK (isfinite(read_at)),
    CONSTRAINT fk_treasury_payout_headroom_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT fk_treasury_payout_headroom_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id)
);
COMMENT ON TABLE public.treasury_payout_headroom IS
    'What a payout lane last read of its treasury, per network and asset: a queued payout or gas top-up above fundable '
    'and within covered waits for treasury funds. Readers take a row while read_at is under 5 minutes old.';

GRANT SELECT, INSERT, UPDATE ON public.treasury_payout_headroom TO fiatless_runtime;
GRANT SELECT ON public.treasury_payout_headroom TO fiatless_admin;

COMMIT;
