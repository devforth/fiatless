BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 211 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Each coin's USD price at the end of each UTC day: the install's own fresh aggregate, written again through the day,
-- so the day's last write is its close. The console values a past day's treasury with it; nothing quotes or pays by it.
CREATE TABLE public.market_rate_daily (
    coin_id uuid NOT NULL,
    day date NOT NULL,
    price numeric NOT NULL,
    observed_at timestamptz NOT NULL,
    CONSTRAINT market_rate_daily_pkey PRIMARY KEY (coin_id, day),
    CONSTRAINT ck_market_rate_daily_price_positive CHECK (
        price > (0)::numeric
        AND price <> ALL (ARRAY['NaN'::numeric, 'Infinity'::numeric, '-Infinity'::numeric])
    ),
    CONSTRAINT ck_market_rate_daily_observed_on_its_day CHECK (
        isfinite(observed_at) AND day = (observed_at AT TIME ZONE 'UTC')::date
    ),
    CONSTRAINT fk_market_rate_daily_coin FOREIGN KEY (coin_id)
        REFERENCES public.coins (id) ON DELETE CASCADE
);
COMMENT ON TABLE public.market_rate_daily IS
    'Each coin''s USD close per UTC day: its last fresh aggregate that day, under the install''s rate policy. A '
    'history for charts only, never a live price.';

GRANT SELECT, INSERT, UPDATE ON public.market_rate_daily TO fiatless_runtime;
GRANT SELECT ON public.market_rate_daily TO fiatless_admin;

-- When each kept USD rate was taken: at the confirmation, or the first fresh one within a day after it. A rate kept
-- before this column was read seconds after its transaction confirmed, a time a revert keeps; one whose confirmation a
-- re-inclusion cleared goes, as its next confirmation keeps its own.
ALTER TABLE public.transaction_usd_rates ADD COLUMN rated_at timestamptz;
UPDATE public.transaction_usd_rates AS kept SET rated_at = confirmed.confirmed_at
  FROM public.chain_transactions AS confirmed
 WHERE confirmed.id = kept.chain_transaction_id AND confirmed.confirmed_at IS NOT NULL;
DELETE FROM public.transaction_usd_rates WHERE rated_at IS NULL;
ALTER TABLE public.transaction_usd_rates
    ALTER COLUMN rated_at SET NOT NULL,
    ADD CONSTRAINT ck_transaction_usd_rates_rated_at_finite CHECK (isfinite(rated_at));
COMMENT ON COLUMN public.transaction_usd_rates.rated_at IS
    'When the rate was taken: as the transaction confirmed, or the first fresh rate within 24 hours after it.';

-- The console shows each payment's and payout's USD at its own rate, never at today's price.
GRANT SELECT ON public.transaction_usd_rates TO fiatless_admin;

COMMIT;
