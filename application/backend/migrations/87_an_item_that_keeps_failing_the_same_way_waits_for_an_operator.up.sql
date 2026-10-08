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

-- A lane item that failed the same way too many times in a row waits here for an operator; its lane's claim
-- skips it until the console's Retry door deletes the row. A counting row is the lane's memory of the run.
CREATE TABLE public.lane_item_quarantine (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    lane text NOT NULL,
    -- A withdrawal, a payout or sweep reconciliation case, a deposit wallet (with its asset) or a history job.
    item_id uuid NOT NULL,
    chain_asset_id uuid,
    blockchain_id uuid NOT NULL REFERENCES public.blockchains(id),
    -- A code, never error text: the console shows it.
    failure_code text NOT NULL,
    consecutive_failures integer NOT NULL,
    status text NOT NULL,
    first_failed_at timestamp with time zone NOT NULL,
    last_failed_at timestamp with time zone NOT NULL,
    quarantined_at timestamp with time zone,
    CONSTRAINT lane_item_quarantine_pkey PRIMARY KEY (id),
    CONSTRAINT uq_lane_item_quarantine_item UNIQUE NULLS NOT DISTINCT (lane, item_id, chain_asset_id),
    CONSTRAINT fk_lane_item_quarantine_asset
        FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT ck_lane_item_quarantine_lane CHECK (
        lane IN ('payout', 'reconciliation', 'sweep_reconciliation', 'sweep_planning', 'sweep_item', 'history')),
    CONSTRAINT ck_lane_item_quarantine_asset CHECK (
        (chain_asset_id IS NOT NULL) = (lane IN ('sweep_planning', 'sweep_item'))),
    CONSTRAINT ck_lane_item_quarantine_status CHECK (status IN ('counting', 'operator_attention')),
    CONSTRAINT ck_lane_item_quarantine_attention CHECK (
        (status = 'operator_attention') = (quarantined_at IS NOT NULL)),
    CONSTRAINT ck_lane_item_quarantine_failures CHECK (consecutive_failures > 0),
    CONSTRAINT ck_lane_item_quarantine_code CHECK (
        btrim(failure_code) <> '' AND length(failure_code) <= 128),
    CONSTRAINT ck_lane_item_quarantine_times CHECK (
        last_failed_at >= first_failed_at
        AND (quarantined_at IS NULL OR quarantined_at >= first_failed_at))
);

ALTER TABLE public.lane_item_quarantine OWNER TO fiatless_schema_owner;

CREATE INDEX idx_lane_item_quarantine_cases ON public.lane_item_quarantine (quarantined_at, id)
    WHERE status = 'operator_attention';

GRANT SELECT, INSERT, UPDATE, DELETE ON public.lane_item_quarantine TO fiatless_runtime;
-- The console lists the cases, and its Retry door deletes one.
GRANT SELECT, DELETE ON public.lane_item_quarantine TO fiatless_admin;

COMMIT;
