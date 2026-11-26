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

ALTER TABLE public.market_rate_source_states
    DROP CONSTRAINT market_rate_source_states_only_a_collector_outlier_returns,
    DROP CONSTRAINT market_rate_source_states_enabled_carries_no_evidence,
    DROP CONSTRAINT market_rate_source_states_evidence_is_whole,
    DROP COLUMN recovering_since,
    DROP COLUMN peer_count,
    ADD COLUMN detail text
        CONSTRAINT market_rate_source_states_detail_shape
        CHECK (detail IS NULL OR (btrim(detail) <> '' AND length(detail) <= 500)),
    ADD CONSTRAINT market_rate_source_states_evidence_is_whole
        CHECK ((observed_price IS NULL) = (peer_median IS NULL)
           AND (peer_median IS NULL) = (deviation_bps IS NULL)),
    ADD CONSTRAINT market_rate_source_states_enabled_carries_no_evidence
        CHECK (NOT enabled OR (observed_price IS NULL AND detail IS NULL));

ALTER TABLE public.market_rate_provider_polls
    DROP CONSTRAINT market_rate_provider_polls_provider_check,
    ADD CONSTRAINT market_rate_provider_polls_provider_check
        CHECK (provider IN ('kraken', 'bitfinex', 'bitstamp', 'gemini', 'coinranking'));
ALTER TABLE public.market_rate_source_states
    DROP CONSTRAINT market_rate_source_states_provider_check,
    ADD CONSTRAINT market_rate_source_states_provider_check
        CHECK (provider IN ('kraken', 'bitfinex', 'bitstamp', 'gemini', 'coinranking'));

COMMIT;
