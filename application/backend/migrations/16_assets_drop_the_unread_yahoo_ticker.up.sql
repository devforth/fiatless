BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 16 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 16 — the asset registry stops carrying a Yahoo Finance ticker.
--
-- coins.yahoo_symbol and tokens.yahoo_symbol were the instrument identity for a
-- rate system that was never built that way. The rate system that shipped reads
-- Kraken, Bitfinex, Bitstamp, Gemini and optionally Coinranking, and finds each
-- coin's identity on those venues in coins.meta.rate_sources (migrations 13 and
-- 14). Nothing reads yahoo_symbol to price anything: it was seeded on eight
-- coins, denormalised onto every token by the console's create/edit hook, shown
-- as two console columns and emitted as one omitempty field on the legacy
-- /api/v1/coins response, which is not mounted on mainnet and is not in
-- docs/openapi/fiatless-v1.yaml at all.
--
-- Dropping it is the point: a column with no reader still looks authoritative
-- to whoever finds it next, and this one holds a ticker for a venue this
-- project does not call.
--
-- No CASCADE. The default RESTRICT is the guard that matters here — it refuses
-- if any view, index or constraint depends on the column, which is the only way
-- this drop could take something live with it. wallet_asset_balances and
-- wallet_transactions (versions 11, 12, 15) select coin.code, coin.symbol,
-- coin.name and coin.logo_url and never this column, so RESTRICT passes; if a
-- future dependant existed, this migration would fail loudly rather than
-- silently dropping it too.
ALTER TABLE public.coins  DROP COLUMN yahoo_symbol;
ALTER TABLE public.tokens DROP COLUMN yahoo_symbol;

COMMIT;
