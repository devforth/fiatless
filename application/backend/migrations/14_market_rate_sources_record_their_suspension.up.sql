BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 14 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- One row per (coin, provider) mapping whose state has ever been decided. The
-- absence of a row means enabled: a source that has never misbehaved needs no
-- record, and a fresh install starts with every mapping contributing.
--
-- The evidence columns are the answer to "why is this off?". A suspension the
-- collector wrote carries the price it saw, the median its peers agreed on, and
-- the distance between them, so an operator can judge the decision instead of
-- trusting it. They are deliberately NOT recomputed on read: they are what was
-- true at the moment the source was dropped.
--
-- No grant to fiatless_admin. The console reaches this through the backend API,
-- which is also the only writer, so there is exactly one path that can change a
-- source's state and it carries the operator identity that used it.
CREATE TABLE public.market_rate_source_states (
    coin_id uuid NOT NULL REFERENCES public.coins(id) ON DELETE CASCADE,
    -- Mirrors market_rate_provider_polls' list rather than referencing it: an
    -- operator may disable a provider that has never completed a poll, and a
    -- foreign key would refuse exactly that.
    provider text NOT NULL
        CHECK (provider IN ('kraken', 'bitfinex', 'bitstamp', 'gemini', 'coinranking')),
    enabled boolean NOT NULL,
    reason text
        CONSTRAINT market_rate_source_states_reason_shape
        CHECK (reason IS NULL OR (btrim(reason) <> '' AND length(reason) <= 200)),
    detail text
        CONSTRAINT market_rate_source_states_detail_shape
        CHECK (detail IS NULL OR (btrim(detail) <> '' AND length(detail) <= 500)),
    observed_price numeric
        CONSTRAINT market_rate_source_states_observed_price_usable
        CHECK (observed_price IS NULL OR (observed_price > 0 AND observed_price NOT IN
            ('NaN'::numeric, 'Infinity'::numeric, '-Infinity'::numeric))),
    peer_median numeric
        CONSTRAINT market_rate_source_states_peer_median_usable
        CHECK (peer_median IS NULL OR (peer_median > 0 AND peer_median NOT IN
            ('NaN'::numeric, 'Infinity'::numeric, '-Infinity'::numeric))),
    deviation_bps integer
        CONSTRAINT market_rate_source_states_deviation_is_a_distance
        CHECK (deviation_bps IS NULL OR deviation_bps >= 0),
    changed_at timestamptz NOT NULL DEFAULT clock_timestamp()
        CONSTRAINT market_rate_source_states_changed_at_finite CHECK (isfinite(changed_at)),
    -- 'collector' is reserved for the automatic path. An operator write carries
    -- its API key identity, so a key called "collector" cannot borrow the
    -- machine's name for a decision a person made.
    changed_by text NOT NULL
        CONSTRAINT market_rate_source_states_changed_by_identity
        CHECK (changed_by = 'collector' OR changed_by ~ '^operator:[!-~]{1,64}$'),
    PRIMARY KEY (coin_id, provider),
    -- Evidence is one fact in three columns. A median with no observation to
    -- compare it against, or a deviation with neither, is not evidence.
    CONSTRAINT market_rate_source_states_evidence_is_whole
        CHECK ((observed_price IS NULL) = (peer_median IS NULL)
           AND (peer_median IS NULL) = (deviation_bps IS NULL)),
    -- Re-enabling clears what justified the suspension. Leaving the numbers on
    -- an enabled row would show an operator a live source next to the price
    -- that once disqualified it.
    CONSTRAINT market_rate_source_states_enabled_carries_no_evidence
        CHECK (NOT enabled OR (observed_price IS NULL AND detail IS NULL)),
    -- A disabled source always says why, in one word an interface can group by.
    CONSTRAINT market_rate_source_states_disabled_states_a_reason
        CHECK (enabled OR reason IS NOT NULL)
);

GRANT SELECT, INSERT, UPDATE ON TABLE public.market_rate_source_states TO fiatless_runtime;

COMMIT;
