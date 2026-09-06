BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 13 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- The schedule is durable so restarts and replicas share the same free quota.
-- A claim advances next_poll_at before any network request begins.
CREATE TABLE public.market_rate_provider_polls (
    provider text PRIMARY KEY
        CHECK (provider IN ('kraken', 'bitfinex', 'bitstamp', 'gemini', 'coinranking')),
    fence bigint NOT NULL CHECK (fence > 0),
    lease_expires_at timestamptz,
    next_poll_at timestamptz NOT NULL,
    last_attempt_at timestamptz NOT NULL,
    last_success_at timestamptz,
    last_error_code text,
    last_coin_code text CHECK (last_coin_code IS NULL OR length(last_coin_code) BETWEEN 1 AND 128),
    consecutive_failures integer NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    CHECK (isfinite(next_poll_at) AND isfinite(last_attempt_at)),
    CHECK (next_poll_at >= last_attempt_at),
    CHECK (lease_expires_at IS NULL OR
           (isfinite(lease_expires_at) AND lease_expires_at > last_attempt_at)),
    CHECK (last_success_at IS NULL OR isfinite(last_success_at)),
    CHECK (last_error_code IS NULL OR last_error_code ~ '^[a-z][a-z0-9_]{0,63}$')
);

CREATE TABLE public.market_rate_observations (
    coin_id uuid NOT NULL REFERENCES public.coins(id) ON DELETE CASCADE,
    provider text NOT NULL REFERENCES public.market_rate_provider_polls(provider),
    quote_currency text NOT NULL CHECK (quote_currency = 'USD'),
    instrument text NOT NULL CHECK (btrim(instrument) <> '' AND length(instrument) <= 128),
    price numeric NOT NULL
        CHECK (price > 0 AND price NOT IN ('NaN'::numeric, 'Infinity'::numeric, '-Infinity'::numeric)),
    source_updated_at timestamptz,
    received_at timestamptz NOT NULL CHECK (isfinite(received_at)),
    PRIMARY KEY (coin_id, provider),
    CHECK (source_updated_at IS NULL OR
           (isfinite(source_updated_at) AND source_updated_at <= received_at + interval '1 minute'))
);

GRANT SELECT, INSERT, UPDATE ON TABLE public.market_rate_provider_polls,
    public.market_rate_observations TO fiatless_runtime;
GRANT SELECT ON TABLE public.market_rate_provider_polls,
    public.market_rate_observations TO fiatless_admin;

-- Initialize only the deterministic starter coins on an existing installation.
-- Operator mappings (including an intentionally empty/null rate_sources) win.
-- The runtime collector reads this metadata; it never writes registry entries.
UPDATE public.coins AS coin
   SET meta = COALESCE(coin.meta, '{}'::jsonb) || jsonb_build_object('rate_sources', seed.sources)
  FROM (VALUES
    ('d98a87b3-39c5-5d08-9340-032cc013bd6f'::uuid, 'btc', '{"kraken":"XXBTZUSD","bitfinex":"tBTCUSD","bitstamp":"btcusd","gemini":"btcusd","coinranking":"Qwsogvtv82FCd"}'::jsonb),
    ('2c7370f6-0db2-5930-9fb5-9f5490a8bf82'::uuid, 'trx', '{"kraken":"TRXUSD","bitfinex":"tTRXUSD","bitstamp":"trxusd","gemini":"trxusd","coinranking":"qUhEFk1I61atv"}'::jsonb),
    ('88364724-5ad8-55af-8b20-b32f2a09c820'::uuid, 'eth', '{"kraken":"XETHZUSD","bitfinex":"tETHUSD","bitstamp":"ethusd","gemini":"ethusd","coinranking":"razxDUgYGNAdQ"}'::jsonb),
    ('142a4958-ac77-58d2-b4f3-268f13fa3abf'::uuid, 'bnb', '{"kraken":"BNBUSD","bitstamp":"bnbusd","gemini":"bnbusd","coinranking":"WcwrkfNI4FUAe"}'::jsonb),
    ('1444f4b3-9256-5cce-ae34-d48715169e0c'::uuid, 'sol', '{"kraken":"SOLUSD","bitfinex":"tSOLUSD","bitstamp":"solusd","gemini":"solusd","coinranking":"zNZHO_Sjf"}'::jsonb),
    ('22466cad-c4f8-5b8a-a84d-78ee9bce7800'::uuid, 'xrp', '{"kraken":"XXRPZUSD","bitfinex":"tXRPUSD","bitstamp":"xrpusd","gemini":"xrpusd","coinranking":"-l8Mn2pVlRs-p"}'::jsonb),
    ('c8bedab4-d38a-5b49-b74d-650853bc9597'::uuid, 'usdt', '{"kraken":"USDTZUSD","bitfinex":"tUSTUSD","bitstamp":"usdtusd","gemini":"usdtusd","coinranking":"HIVsRcGKkPFtW"}'::jsonb),
    ('caebcb6b-a85a-54e7-a533-95a09b874e04'::uuid, 'usdc', '{"kraken":"USDCUSD","bitfinex":"tUDCUSD","bitstamp":"usdcusd","gemini":"usdcusd","coinranking":"aKzUVe4Hh_CON"}'::jsonb)
  ) AS seed(id, code, sources)
 WHERE coin.id = seed.id AND coin.code = seed.code
   AND (coin.meta IS NULL OR jsonb_typeof(coin.meta) = 'object')
   AND NOT (COALESCE(coin.meta, '{}'::jsonb) ? 'rate_sources');

COMMIT;
