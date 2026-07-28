BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 65 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Restore the pre-edit spelling of migration 44: window closure alone admits a
-- second XRPL intent again, the lifecycle guard returns to migration 6's
-- transition table, and the absence proof is dropped.
--
-- Order is load-bearing: the lifecycle guard has to stop calling the function
-- before the function can be dropped.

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

    -- IOUs are not decoded by this deployment's canonical XRPL runtime, so a
    -- withdrawal of one could be signed and sent but never settled: nothing would
    -- ever observe it arriving. Native XRP only, until the decoder grows an IOU
    -- arm and the allowlist grows a binding — one change, or neither.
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

    -- THE SINGLE-SEND RULE.
    --
    -- A previous intent for this withdrawal blocks a new signing unless one of
    -- two things is true, and XRPL is the only chain here where BOTH are
    -- available:
    --
    --   1. the new intent REUSES the same account sequence. XRPL consumes a
    --      sequence on inclusion and rejects any other transaction bearing it, so
    --      the two are mutually exclusive on chain and at most one can land. This
    --      is what makes a fee bump free.
    --
    --   2. the previous intent's ledger window has CLOSED and nothing carries its
    --      hash. Once a ledger at or above its LastLedgerSequence is validated the
    --      transaction is permanently unincludable — a proof of non-delivery that
    --      needs no clock, because a ledger index cannot drift.
    --
    -- Anything else — a different sequence while the old window is still open —
    -- is two independently includable transactions for one obligation.
    SELECT previous.signed_transaction_intent_id, previous.account_sequence
      INTO conflicting_intent, conflicting_sequence
      FROM public.xrpl_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND previous.account_sequence IS DISTINCT FROM NEW.account_sequence
       AND previous.last_ledger_sequence >= NEW.signed_at_ledger
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'withdrawal % already has signed intent % at sequence % whose ledger window is still open; reuse that sequence or wait for ledger %',
            NEW.withdrawal_id, conflicting_intent, conflicting_sequence,
            NEW.signed_at_ledger
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$$;
CREATE OR REPLACE FUNCTION public.protect_withdrawal_identity_and_lifecycle()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
       NEW.source IS DISTINCT FROM OLD.source OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.destination_type IS DISTINCT FROM OLD.destination_type OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.destination_tag IS DISTINCT FROM OLD.destination_tag OR
       NEW.destination_memo IS DISTINCT FROM OLD.destination_memo OR
       NEW.fee_policy IS DISTINCT FROM OLD.fee_policy OR
       NEW.requested_by IS DISTINCT FROM OLD.requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'withdrawal command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status IN ('confirmed', 'failed', 'cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal withdrawal is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('signing', 'failed', 'cancelled')) OR
        (OLD.status = 'signing' AND NEW.status IN ('queued', 'broadcast', 'failed')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirming', 'confirmed', 'failed')) OR
        (OLD.status = 'confirming' AND NEW.status IN ('confirmed', 'failed'))
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

DROP FUNCTION IF EXISTS public.xrpl_signed_send_is_provably_absent(UUID, UUID);

COMMIT;
