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

-- Prices come from five keyless venues (rates.supportedProviders): Coinranking leaves with its rows and its
-- mappings, and BTSE joins Kraken, Bitfinex, Bitstamp and Gemini; its TRX-USD market trades every few seconds
-- where theirs go quiet for an hour.
DELETE FROM public.market_rate_observations WHERE provider = 'coinranking';
DELETE FROM public.market_rate_source_states WHERE provider = 'coinranking';
DELETE FROM public.market_rate_provider_polls WHERE provider = 'coinranking';
UPDATE public.coins
   SET meta = jsonb_set(meta, '{rate_sources}', (meta->'rate_sources') - 'coinranking')
 WHERE jsonb_typeof(meta->'rate_sources') = 'object' AND meta->'rate_sources' ? 'coinranking';

ALTER TABLE public.market_rate_provider_polls
    DROP CONSTRAINT market_rate_provider_polls_provider_check,
    ADD CONSTRAINT market_rate_provider_polls_provider_check
        CHECK (provider IN ('kraken', 'bitfinex', 'bitstamp', 'gemini', 'btse'));
ALTER TABLE public.market_rate_source_states
    DROP CONSTRAINT market_rate_source_states_provider_check,
    ADD CONSTRAINT market_rate_source_states_provider_check
        CHECK (provider IN ('kraken', 'bitfinex', 'bitstamp', 'gemini', 'btse'));

-- A seeded coin an operator left mapped gains its BTSE pair (constants.Coins); an emptied mapping stays empty.
UPDATE public.coins AS coin
   SET meta = jsonb_set(coin.meta, '{rate_sources,btse}', to_jsonb(seed.pair))
  FROM (VALUES
    ('d98a87b3-39c5-5d08-9340-032cc013bd6f'::uuid, 'BTC-USD'),
    ('2c7370f6-0db2-5930-9fb5-9f5490a8bf82'::uuid, 'TRX-USD'),
    ('88364724-5ad8-55af-8b20-b32f2a09c820'::uuid, 'ETH-USD'),
    ('142a4958-ac77-58d2-b4f3-268f13fa3abf'::uuid, 'BNB-USD'),
    ('1444f4b3-9256-5cce-ae34-d48715169e0c'::uuid, 'SOL-USD'),
    ('22466cad-c4f8-5b8a-a84d-78ee9bce7800'::uuid, 'XRP-USD')
  ) AS seed(id, pair)
 WHERE coin.id = seed.id
   AND jsonb_typeof(coin.meta->'rate_sources') = 'object'
   AND coin.meta->'rate_sources' <> '{}'::jsonb
   AND NOT coin.meta->'rate_sources' ? 'btse';

-- A suspension keeps how many fresh sources its median was taken over, in place of the sentence that said so; a
-- suspended source near its peers again keeps since when, and returns after rates.RecoveryCooldown. Only the
-- collector's own outlier waits: a person's suspension stays theirs.
ALTER TABLE public.market_rate_source_states
    ADD COLUMN peer_count integer
        CONSTRAINT market_rate_source_states_peer_count_is_a_quorum CHECK (peer_count IS NULL OR peer_count >= 3),
    ADD COLUMN recovering_since timestamp with time zone
        CONSTRAINT market_rate_source_states_recovering_since_finite CHECK (isfinite(recovering_since));
UPDATE public.market_rate_source_states
   SET peer_count = substring(detail FROM 'from the ([0-9]+)-source median')::integer
 WHERE observed_price IS NOT NULL;
ALTER TABLE public.market_rate_source_states
    DROP CONSTRAINT market_rate_source_states_enabled_carries_no_evidence,
    DROP CONSTRAINT market_rate_source_states_evidence_is_whole,
    DROP COLUMN detail,
    ADD CONSTRAINT market_rate_source_states_evidence_is_whole
        CHECK ((observed_price IS NULL) = (peer_median IS NULL)
           AND (peer_median IS NULL) = (deviation_bps IS NULL)
           AND (deviation_bps IS NULL) = (peer_count IS NULL)),
    ADD CONSTRAINT market_rate_source_states_enabled_carries_no_evidence
        CHECK (NOT enabled OR observed_price IS NULL),
    ADD CONSTRAINT market_rate_source_states_only_a_collector_outlier_returns
        CHECK (recovering_since IS NULL
            OR (NOT enabled AND changed_by = 'collector' AND reason IS NOT DISTINCT FROM 'outlier'));

COMMIT;
