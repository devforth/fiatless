BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 223 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- An address accepts every active asset of its network, so the assets each one asked for and the arrivals nobody asked
-- for go: nothing writes or reads them. First what reads them, each function with its triggers, then the tables.
DROP VIEW IF EXISTS public.unrequested_arrivals;
DROP FUNCTION IF EXISTS public.unrequested_arrival_review(uuid[]);
DROP FUNCTION IF EXISTS public.unrequested_arrival_review(uuid, uuid);
DROP FUNCTION IF EXISTS public.protect_unrequested_arrival_incident() CASCADE;
DROP FUNCTION IF EXISTS public.validate_deposit_requested_asset_state() CASCADE;
-- It still reads accepts_all_assets; its definition makes it and its trigger again before the api can start.
DROP FUNCTION IF EXISTS public.protect_deposit_wallet_identity() CASCADE;
DROP TABLE public.unrequested_arrival_payments;
DROP TABLE public.unrequested_arrival_dismissals;
DROP TABLE public.unrequested_arrival_incidents;
DROP TABLE public.deposit_wallet_requested_assets;

-- Its partial index idx_deposit_wallets_all_assets goes with it.
ALTER TABLE public.deposit_wallets DROP COLUMN accepts_all_assets;

COMMIT;
