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

-- When the planner last started a pass of a network with an interval: auto sweep runs it again only that long after.
ALTER TABLE public.chain_sweep_switches ADD COLUMN last_pass_at timestamp(6) with time zone;

-- A deposit wallet's sweeps of an asset by time: the planner's newest one, and the unswept rule's confirmed ones.
CREATE INDEX idx_withdrawals_sweep_source_wallet ON public.withdrawals USING btree (source_wallet_id, chain_asset_id,
    created_at) WHERE kind = 'sweep';

-- Never read: every reader keys a credit by its effect, wallet or asset.
ALTER TABLE public.unswept_deposit_credits DROP COLUMN blockchain_id;

-- A credit is handled by an old sweep item, a confirmed sweep of its wallet and asset created after it confirmed, or a
-- zero or below-policy verdict decided after it confirmed; never by a sweep the chain failed.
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
        chain_effect_id, chain_asset_id, deposit_wallet_id, confirmed_at, credited_at)
    SELECT credit.id, credit.chain_asset_id, deposit.id, chain_tx.confirmed_at, credit.created_at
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
       -- The wallet's sweeps after the credit by their index alone, as its items are read.
       AND NOT EXISTS (
           SELECT 1
             FROM (SELECT sweep.status FROM public.withdrawals AS sweep
                    WHERE sweep.source_wallet_id = deposit.id AND sweep.chain_asset_id = credit.chain_asset_id
                      AND sweep.kind = 'sweep' AND sweep.created_at > chain_tx.confirmed_at
                   OFFSET 0) AS sweep
            WHERE sweep.status = 'confirmed')
       AND NOT EXISTS (
           SELECT 1 FROM public.sweep_verdicts AS verdict
            WHERE verdict.deposit_wallet_id = deposit.id AND verdict.chain_asset_id = credit.chain_asset_id
              AND verdict.verdict IN ('zero_balance', 'below_threshold') AND verdict.decided_at > chain_tx.confirmed_at)
    ON CONFLICT (chain_effect_id) DO NOTHING;
END;
$function$;

-- A sweep that confirms drops the credits it handles by index; one that leaves confirmed owes its wallet's week again.
CREATE FUNCTION public.settle_credits_of_changed_sweep()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    IF NEW.status = 'confirmed' THEN
        DELETE FROM public.unswept_deposit_credits AS credit
         WHERE credit.deposit_wallet_id = NEW.source_wallet_id AND credit.chain_asset_id = NEW.chain_asset_id
           AND credit.confirmed_at < NEW.created_at;
    ELSE
        PERFORM public.refresh_unswept_deposit_pair(NEW.source_wallet_id, NEW.chain_asset_id);
    END IF;
    RETURN NULL;
END;
$function$;

-- A zero or below-policy verdict drops the credits it handles; one replaced by another answer owes them again.
CREATE FUNCTION public.settle_credits_of_changed_sweep_verdict()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF OLD.verdict IN ('zero_balance', 'below_threshold') THEN
            PERFORM public.refresh_unswept_deposit_pair(OLD.deposit_wallet_id, OLD.chain_asset_id);
        END IF;
        RETURN NULL;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.verdict IN ('zero_balance', 'below_threshold') AND (
           NEW.verdict NOT IN ('zero_balance', 'below_threshold') OR
           (OLD.deposit_wallet_id, OLD.chain_asset_id) IS DISTINCT FROM (NEW.deposit_wallet_id, NEW.chain_asset_id)) THEN
        PERFORM public.refresh_unswept_deposit_pair(OLD.deposit_wallet_id, OLD.chain_asset_id);
    END IF;
    IF NEW.verdict IN ('zero_balance', 'below_threshold') THEN
        DELETE FROM public.unswept_deposit_credits AS credit
         WHERE credit.deposit_wallet_id = NEW.deposit_wallet_id AND credit.chain_asset_id = NEW.chain_asset_id
           AND credit.confirmed_at < NEW.decided_at;
    END IF;
    RETURN NULL;
END;
$function$;

CREATE TRIGGER withdrawals_settle_deposit_credits
    AFTER UPDATE OF status ON public.withdrawals
    FOR EACH ROW
    WHEN (NEW.kind = 'sweep' AND (OLD.status = 'confirmed') IS DISTINCT FROM (NEW.status = 'confirmed'))
    EXECUTE FUNCTION public.settle_credits_of_changed_sweep();
CREATE TRIGGER sweep_verdicts_settle_deposit_credits
    AFTER INSERT OR UPDATE OR DELETE ON public.sweep_verdicts
    FOR EACH ROW EXECUTE FUNCTION public.settle_credits_of_changed_sweep_verdict();

COMMIT;
