BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 16 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of version 16.
--
-- THE EMPTINESS GUARD MOVES AGAIN, for the reason versions 9 through 15 state:
-- it lives on the HEAD migration's down because golang-migrate runs downs
-- newest-first, so the head's down is the first statement of any rollback and
-- nothing below it is reachable without passing it. This migration moved the
-- head, so it carries its own copy forward; the copies left behind on 15 and
-- below stay where they are, because `migrate down 1` runs THIS file and stops.
--
-- Dropping a column DOES destroy evidence, unlike version 15's view swap, so
-- here the fence is guarding this file's own statements as well as everything
-- below it.
--
-- THE LOCK MOVES WITH THE GUARD, as at versions 9 through 15: the guard reads
-- every table to decide whether anything is at stake, and without the lock
-- already held a writer could commit between that read and the statements it
-- gates. Sessions first, always. See rollback_lock_order_test.go.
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
LOCK TABLE public.market_rate_provider_polls, public.market_rate_observations,
           public.market_rate_source_states
    IN ACCESS EXCLUSIVE MODE;
-- The two tables this file rewrites, so the guard's reading of them below and
-- the ALTERs and UPDATEs it gates see the same rows.
LOCK TABLE public.coins, public.tokens IN ACCESS EXCLUSIVE MODE;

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
        IF relation = 'projects' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE id <> %L'
                '     OR metadata->>''provisioned_by'' IS DISTINCT FROM %L)',
                relation, '00000000-0000-0000-0000-000000000001',
                'migration:8_functions_triggers_views_constraints_grants') INTO occupied;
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

-- Version 1's declaration of both columns, restored: character varying(50),
-- nullable, no default.
--
-- WHAT THIS ROLLBACK CANNOT PUT BACK. A dropped column takes its values with
-- it, and Postgres keeps no copy. The seed values below are recoverable because
-- they were constants; an operator's hand-edited yahoo_symbol on any coin or
-- token is gone for good, and no down migration can pretend otherwise. If one
-- ever mattered, it has to be exported before `migrate down`, not after.
--
-- The ordinal position does not come back either: version 1 declared this
-- column between logo_url and is_active on coins, and between logo_url and
-- created_at on tokens, while ADD COLUMN appends. The rolled-back table means
-- what version 1 meant; a pg_dump of it orders the columns differently.
ALTER TABLE public.coins  ADD COLUMN yahoo_symbol character varying(50);
ALTER TABLE public.tokens ADD COLUMN yahoo_symbol character varying(50);

-- The values version 16 removed, copied out of internal/constants/coins.go
-- before that file dropped the field. Restoring the column without them would
-- leave a schema that is the right shape and says nothing, which is not the
-- schema this rollback claims to restore. This file is now the only place these
-- eight strings exist.
--
-- The emptiness fence above means a permitted rollback finds coins empty, so in
-- practice these UPDATEs write nothing: the seed is written by the application
-- at startup (constants.InitDatabaseData), never by a migration. They are here so
-- that a database seeded and then emptied — or one restored from a dump of the
-- rows alone — comes back to the same registry, and so that the values survive
-- the deletion at all.
UPDATE public.coins AS c
   SET yahoo_symbol = seed.ticker
  FROM (VALUES
            ('trx',  'TRX-USD'),
            ('eth',  'ETH-USD'),
            ('bnb',  'BNB-USD'),
            ('btc',  'BTC-USD'),
            ('sol',  'SOL-USD'),
            ('xrp',  'XRP-USD'),
            ('usdt', 'USDT-USD'),
            ('usdc', 'USDC-USD')
       ) AS seed(code, ticker)
 WHERE c.code = seed.code;

-- Every token carried a denormalised copy of its coin's ticker, written by the
-- console's create/edit hook (resources/tokens.ts, fillLogicalFromCoin) and by
-- the seeder. Deriving it from the coin here is that same rule, so a token can
-- never come back holding a ticker its coin does not have.
UPDATE public.tokens AS t
   SET yahoo_symbol = c.yahoo_symbol
  FROM public.coins AS c
 WHERE c.id = t.coin_id;

COMMIT;
