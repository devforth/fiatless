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

-- Rollback: version 179's catalog. The lock and the evidence guard are the previous head's.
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

DROP TRIGGER sweep_verdicts_settle_deposit_credits ON public.sweep_verdicts;
DROP TRIGGER withdrawals_settle_deposit_credits ON public.withdrawals;
DROP FUNCTION public.settle_credits_of_changed_sweep_verdict();
DROP FUNCTION public.settle_credits_of_changed_sweep();

CREATE OR REPLACE FUNCTION public.refresh_unswept_deposit_credits(effect_ids uuid[])
RETURNS void
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    DELETE FROM public.unswept_deposit_credits AS credit WHERE credit.chain_effect_id = ANY (effect_ids);
    INSERT INTO public.unswept_deposit_credits (
        chain_effect_id, blockchain_id, chain_asset_id, deposit_wallet_id, confirmed_at, credited_at)
    SELECT credit.id, credit.blockchain_id, credit.chain_asset_id, deposit.id, chain_tx.confirmed_at, credit.created_at
      FROM unnest(effect_ids) AS owed(id)
     CROSS JOIN LATERAL (
           SELECT credit.id, credit.blockchain_id, credit.chain_asset_id, credit.wallet_id, credit.event_id,
                  credit.created_at
             FROM public.chain_effects AS credit
            WHERE credit.id = owed.id AND credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta'
              AND credit.amount > 0
           OFFSET 0) AS credit
     CROSS JOIN LATERAL (
           SELECT deposit.id FROM public.deposit_wallets AS deposit WHERE deposit.wallet_id = credit.wallet_id
           OFFSET 0) AS deposit
     -- Each by its key alone (OFFSET 0): stale statistics otherwise read every confirmed transaction of the network,
     -- or every event of it, once per credit.
     CROSS JOIN LATERAL (
           SELECT event.blockchain_id, event.chain_transaction_id, event.status, event.finality
             FROM public.chain_events AS event WHERE event.id = credit.event_id
           OFFSET 0) AS event
     CROSS JOIN LATERAL (
           SELECT chain_tx.blockchain_id, chain_tx.state, chain_tx.confirmed_at
             FROM public.chain_transactions AS chain_tx WHERE chain_tx.id = event.chain_transaction_id
           OFFSET 0) AS chain_tx
     WHERE event.blockchain_id = credit.blockchain_id
       AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
       AND chain_tx.blockchain_id = event.blockchain_id AND chain_tx.state = 'confirmed'
       AND EXISTS (SELECT 1 FROM public.chain_sweep_policies AS policy WHERE policy.chain_asset_id = credit.chain_asset_id)
       -- The wallet's items by index alone: as an anti-join, a plan sized for thousands of credits read every item
       -- of every wallet once per credit and asked each whether it is a verdict.
       AND NOT EXISTS (
           SELECT 1
             FROM (SELECT item.id, item.created_at FROM public.evm_sweep_items AS item
                    WHERE item.deposit_wallet_id = deposit.id AND item.chain_asset_id = credit.chain_asset_id
                   OFFSET 0) AS item
            WHERE item.created_at > chain_tx.confirmed_at AND public.sweep_item_handles_credits(item.id))
    ON CONFLICT (chain_effect_id) DO NOTHING;
END;
$function$;

-- Recreated empty, as the evidence guard proves it is, so blockchain_id returns to its place.
DROP TABLE public.unswept_deposit_credits;
CREATE TABLE public.unswept_deposit_credits (
    chain_effect_id uuid PRIMARY KEY,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    deposit_wallet_id uuid NOT NULL,
    confirmed_at timestamptz NOT NULL,
    credited_at timestamptz NOT NULL
);
CREATE INDEX idx_unswept_deposit_credits_oldest
    ON public.unswept_deposit_credits (chain_asset_id, confirmed_at) INCLUDE (credited_at);
CREATE INDEX idx_unswept_deposit_credits_wallet
    ON public.unswept_deposit_credits (deposit_wallet_id, chain_asset_id, confirmed_at);

CREATE TRIGGER unswept_deposit_credits_follow_credits
    BEFORE INSERT OR UPDATE OR DELETE ON public.unswept_deposit_credits
    FOR EACH ROW EXECUTE FUNCTION public.reject_direct_unswept_deposit_credit_write();

GRANT SELECT, INSERT, UPDATE, DELETE ON public.unswept_deposit_credits TO fiatless_runtime;

DROP INDEX public.idx_withdrawals_sweep_source_wallet;

ALTER TABLE public.chain_sweep_switches DROP COLUMN last_pass_at;

COMMIT;
