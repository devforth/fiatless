BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 235 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Every table a dropped trigger is on and both verdict tables, locked first: the checkpoint holds back each writer of a
-- block and the confirmation worker, then an address issue's order. fiatless migrate runs a file that loses a deadlock
-- again.
LOCK TABLE public.chain_sync_checkpoints, public.wallet_meta, public.wallets, public.chain_runtime_identities,
    public.chain_transactions, public.chain_events, public.chain_effects, public.own_spend_verdicts,
    public.pending_own_spend_verdicts
    IN ACCESS EXCLUSIVE MODE;

-- It reads the table that goes; the definitions make it again. A new database has neither it nor the functions yet.
DROP VIEW IF EXISTS public.customer_payments;

-- own_spend_verdicts now holds a pending payment's verdicts too. What it holds of one is from a confirmation a reorg took
-- back; a pending payment with no verdict kept is judged from its effects.
DELETE FROM public.own_spend_verdicts AS stale
 USING public.chain_transactions AS payment
 WHERE payment.id = stale.chain_transaction_id AND payment.state IN ('detected', 'confirming');
INSERT INTO public.own_spend_verdicts (chain_transaction_id, chain_asset_id, sent_by_own_wallet)
SELECT payment.id, verdict.key::uuid, verdict.value::boolean
  FROM public.pending_own_spend_verdicts AS kept
  JOIN public.chain_transactions AS payment ON payment.id = kept.chain_transaction_id
 CROSS JOIN LATERAL jsonb_each_text(kept.verdicts) AS verdict
 WHERE payment.state IN ('detected', 'confirming');

DROP FUNCTION IF EXISTS public.forget_pending_own_spends_of_changed_effects() CASCADE;
DROP FUNCTION IF EXISTS public.forget_pending_own_spends_of_changed_events() CASCADE;
DROP FUNCTION IF EXISTS public.forget_pending_own_spends_of_changed_transaction() CASCADE;
DROP FUNCTION IF EXISTS public.forget_pending_own_spends_of_changed_wallets() CASCADE;
DROP FUNCTION IF EXISTS public.forget_pending_own_spends(uuid[]);
DROP TABLE public.pending_own_spend_verdicts;

COMMIT;
