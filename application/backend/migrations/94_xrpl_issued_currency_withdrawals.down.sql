-- Migration 94 rollback — XRPL withdrawals forget issued currencies.
--
-- It restores migration 44's guard body verbatim and REFUSES rather than
-- truncating if any issued intent already exists. Dropping the columns out from
-- under a signed intent would erase the record of what was signed, and a signed
-- transaction whose parameters nobody can reconstruct is a payment nobody can
-- reason about afterwards.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 94 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

DO $migration94_down_guard$
DECLARE
    live BIGINT;
BEGIN
    SELECT count(*) INTO live
      FROM public.xrpl_transaction_intents
     WHERE issued_value IS NOT NULL;
    IF live > 0 THEN
        RAISE EXCEPTION
            'cannot roll back migration 94: % signed XRPL intent(s) carry an issued-currency amount', live
            USING ERRCODE = '55000';
    END IF;
END;
$migration94_down_guard$;

-- Restores migration 44's definition exactly.
CREATE OR REPLACE FUNCTION public.validate_new_xrpl_transaction_intent()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    intent_protocol TEXT;
    intent_withdrawal UUID;
    intent_project UUID;
    intent_blockchain UUID;
    intent_asset UUID;
    withdrawal_asset UUID;
    asset_standard TEXT;
    conflicting_intent UUID;
    conflicting_sequence BIGINT;
    conflicting_hash TEXT;
BEGIN
    SELECT intent.protocol, intent.withdrawal_id, intent.project_id,
           intent.blockchain_id, intent.chain_asset_id
      INTO intent_protocol, intent_withdrawal, intent_project,
           intent_blockchain, intent_asset
      FROM public.signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'XRPL transaction intent has no signed transaction intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'xrpl' THEN
        RAISE EXCEPTION 'XRPL transaction intent must describe an xrpl protocol intent, got %',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
       intent_project IS DISTINCT FROM NEW.project_id OR
       intent_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'XRPL transaction intent scope differs from its signed intent'
            USING ERRCODE = '23514';
    END IF;

    SELECT withdrawal.chain_asset_id INTO withdrawal_asset
      FROM public.withdrawals AS withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id;
    IF NOT FOUND OR withdrawal_asset IS DISTINCT FROM intent_asset THEN
        RAISE EXCEPTION 'XRPL transaction intent asset differs from its withdrawal'
            USING ERRCODE = '23514';
    END IF;
    SELECT asset.standard INTO asset_standard
      FROM public.chain_assets AS asset
     WHERE asset.id = withdrawal_asset
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'XRPL transaction intent asset is missing'
            USING ERRCODE = '23503';
    END IF;
    IF asset_standard <> 'native' THEN
        RAISE EXCEPTION 'XRPL withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    SELECT previous.signed_transaction_intent_id, previous.account_sequence
      INTO conflicting_intent, conflicting_sequence
      FROM public.xrpl_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND previous.account_sequence IS DISTINCT FROM NEW.account_sequence
     LIMIT 1;
    IF FOUND AND NOT public.xrpl_signed_send_is_provably_absent(
            NEW.withdrawal_id, NEW.blockchain_id) THEN
        SELECT landed.tx_hash INTO conflicting_hash
          FROM public.signed_transaction_intents AS signed
          JOIN public.chain_transactions AS landed
            ON landed.blockchain_id = signed.blockchain_id
           AND landed.tx_hash = signed.tx_hash
         WHERE signed.withdrawal_id = NEW.withdrawal_id
           AND signed.blockchain_id = NEW.blockchain_id
           AND signed.protocol = 'xrpl'
         LIMIT 1;
        IF conflicting_hash IS NOT NULL THEN
            RAISE EXCEPTION
                'withdrawal % already has signed intent % at sequence % whose transaction % is on chain; that signing consumed its sequence and paying again would pay twice',
                NEW.withdrawal_id, conflicting_intent, conflicting_sequence,
                conflicting_hash
                USING ERRCODE = '55000';
        END IF;
        RAISE EXCEPTION
            'withdrawal % already has signed intent % at sequence % whose ledger window is still open as far as this deployment has ingested; reuse that sequence, or wait until the canonical lane has read past its LastLedgerSequence',
            NEW.withdrawal_id, conflicting_intent, conflicting_sequence
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$$;

ALTER TABLE public.xrpl_transaction_intents
    DROP CONSTRAINT IF EXISTS ck_xrpl_transaction_intents_issued_value,
    DROP CONSTRAINT IF EXISTS ck_xrpl_transaction_intents_issued_issuer,
    DROP CONSTRAINT IF EXISTS ck_xrpl_transaction_intents_issued_currency,
    DROP CONSTRAINT IF EXISTS ck_xrpl_transaction_intents_one_amount,
    DROP COLUMN IF EXISTS issued_value,
    DROP COLUMN IF EXISTS issued_issuer,
    DROP COLUMN IF EXISTS issued_currency,
    ALTER COLUMN amount_drops SET NOT NULL;

COMMIT;
