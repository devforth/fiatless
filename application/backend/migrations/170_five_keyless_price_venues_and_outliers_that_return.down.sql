BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback: Coinranking's CHECKs and the suspension sentence return; BTSE, the peer count and the wait go. The lock
-- and the evidence guard are the previous head's, so no price, mapping or suspension is lost on the way down.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items,
           public.evm_sweep_fee_reservations,
           public.evm_sweep_leg_executions,
           public.evm_sweep_signed_transaction_intents,
           public.evm_sweep_native_plans,
           public.evm_sweep_erc20_plans,
           public.evm_sweep_erc20_plan_legs,
           public.evm_sweep_balance_observations,
           public.evm_sweep_erc20_balance_observations,
           public.evm_sweep_nonce_allocations,
           public.evm_sweep_transaction_links,
           public.evm_sweep_fee_settlements
    IN ACCESS EXCLUSIVE MODE;

DO $evidence$
DECLARE
    relation text;
    occupied boolean;
    witness text := NULL;
BEGIN
    FOR relation IN
        SELECT c.relname
          FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public'
           AND c.relkind = 'r'
           AND c.relname <> 'schema_migrations'
         ORDER BY c.relname
    LOOP
        IF relation = 'admin_roles' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE name <> %L OR permissions <> %L::jsonb)',
                relation, 'security_admin', '["*"]') INTO occupied;
        ELSE
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I)', relation)
              INTO occupied;
        END IF;
        IF occupied THEN
            witness := relation;
            EXIT;
        END IF;
    END LOOP;

    IF witness IS NOT NULL THEN
        RAISE EXCEPTION
            'refusing to roll back the v1 baseline: public.% still holds rows', witness
            USING ERRCODE = '55000',
                  HINT = 'Export the data first, or repair forward with a new migration.';
    END IF;
END;
$evidence$;

-- Empty here (the evidence guard), so made again as version 169 had it: ADD COLUMN would put detail last.
DROP TABLE public.market_rate_source_states;

CREATE TABLE public.market_rate_source_states (
    coin_id uuid NOT NULL REFERENCES public.coins(id) ON DELETE CASCADE,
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
    changed_by text NOT NULL
        CONSTRAINT market_rate_source_states_changed_by_identity
        CHECK (changed_by = 'collector' OR changed_by ~ '^operator:[!-~]{1,64}$'),
    PRIMARY KEY (coin_id, provider),
    CONSTRAINT market_rate_source_states_evidence_is_whole
        CHECK ((observed_price IS NULL) = (peer_median IS NULL)
           AND (peer_median IS NULL) = (deviation_bps IS NULL)),
    CONSTRAINT market_rate_source_states_enabled_carries_no_evidence
        CHECK (NOT enabled OR (observed_price IS NULL AND detail IS NULL)),
    CONSTRAINT market_rate_source_states_disabled_states_a_reason
        CHECK (enabled OR reason IS NOT NULL)
);

GRANT SELECT, INSERT, UPDATE ON TABLE public.market_rate_source_states TO fiatless_runtime;
GRANT SELECT ON TABLE public.market_rate_source_states TO fiatless_admin;

CREATE TRIGGER market_rate_source_states_console_notify
    AFTER INSERT OR UPDATE ON public.market_rate_source_states
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

ALTER TABLE public.market_rate_provider_polls
    DROP CONSTRAINT market_rate_provider_polls_provider_check,
    ADD CONSTRAINT market_rate_provider_polls_provider_check
        CHECK (provider IN ('kraken', 'bitfinex', 'bitstamp', 'gemini', 'coinranking'));

COMMIT;
