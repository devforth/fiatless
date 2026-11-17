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

-- A token whose payouts need a fee limit above what may be signed waits as one row, not a write to each payout.
CREATE TABLE public.outbound_fee_limit_holds (
    blockchain_id uuid NOT NULL REFERENCES public.blockchains(id),
    chain_asset_id uuid NOT NULL,
    -- The payout whose fee check held the token: it alone is still claimed, to ask the price at each retry.
    withdrawal_id uuid NOT NULL,
    held_until timestamp with time zone NOT NULL,
    updated_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT outbound_fee_limit_holds_pkey PRIMARY KEY (blockchain_id, chain_asset_id),
    CONSTRAINT fk_outbound_fee_limit_holds_asset
        FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets (id, blockchain_id)
);

ALTER TABLE public.outbound_fee_limit_holds OWNER TO fiatless_schema_owner;

GRANT SELECT, INSERT, UPDATE, DELETE ON public.outbound_fee_limit_holds TO fiatless_runtime;

-- One session of an asset plans at a time; one still draining lets the next open, so a wallet with news does not wait
-- for a long drain. The planner leaves the wallets an earlier session still sweeps to it.
DROP INDEX public.uq_evm_sweep_sessions_active_asset;
CREATE UNIQUE INDEX uq_evm_sweep_sessions_active_asset ON public.evm_sweep_sessions USING btree (blockchain_id, chain_asset_id) WHERE (((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('planning'::character varying)::text])) AND (completed_at IS NULL));

-- The sessions still draining, by asset and age: reservation finds the following ones by it.
CREATE INDEX idx_evm_sweep_sessions_draining ON public.evm_sweep_sessions USING btree (blockchain_id, chain_asset_id, created_at) WHERE (((status)::text = 'planned'::text) AND (completed_at IS NULL));

COMMIT;
