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

-- Rollback: a recovery may again move an EVM payout that holds a live nonce out of signing.
-- The lock and the evidence guard are the previous head's.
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

CREATE OR REPLACE FUNCTION public.protect_withdrawal_identity_and_lifecycle()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    unchanged public.withdrawals;
    outcome_changed BOOLEAN := FALSE;
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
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

    IF OLD.status IN ('confirmed', 'failed') AND NEW.status IN ('confirmed', 'failed') AND
       NEW.status <> OLD.status AND
       (NEW.status = 'confirmed' OR NEW.failure_code IN ('protocol_execution_failed', 'failed_by_operator')) THEN
        unchanged := NEW;
        unchanged.status := OLD.status;
        unchanged.failure_code := OLD.failure_code;
        unchanged.failure_message := OLD.failure_message;
        unchanged.failure_retryable := OLD.failure_retryable;
        unchanged.completed_at := OLD.completed_at;
        unchanged.updated_at := OLD.updated_at;
        outcome_changed := unchanged IS NOT DISTINCT FROM OLD AND (EXISTS (
            SELECT 1
              FROM public.outbound_canonical_reorg_cases AS reorg
              JOIN public.chain_transactions AS landed
                ON landed.id = reorg.chain_transaction_id
               AND landed.blockchain_id = reorg.blockchain_id
             WHERE reorg.withdrawal_id = OLD.id
               AND reorg.status IN ('open', 'reappeared')
               AND landed.state = 'confirmed'
               AND NEW.failure_code IS DISTINCT FROM 'failed_by_operator'
               AND public.withdrawal_transaction_outcome(OLD.id, landed.id) = (NEW.status = 'confirmed')) OR (
            -- A confirmed Tron payout a reorg took that can land no more, failed by the reorg case's door.
            NEW.failure_code = 'failed_by_operator' AND
            public.tron_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) AND EXISTS (
                SELECT 1
                  FROM public.outbound_canonical_reorg_cases AS reorg
                  JOIN public.chain_transactions AS reverted
                    ON reverted.id = reorg.chain_transaction_id
                   AND reverted.blockchain_id = reorg.blockchain_id
                 WHERE reorg.withdrawal_id = OLD.id
                   AND reorg.status IN ('open', 'operator_attention')
                   AND reorg.former_withdrawal_status = 'confirmed'
                   AND reverted.state = 'reverted')));
    END IF;

    IF OLD.status IN ('confirmed', 'failed', 'cancelled') AND NEW IS DISTINCT FROM OLD AND
       NOT outcome_changed THEN
        RAISE EXCEPTION 'terminal withdrawal is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('signing', 'failed')) OR
        (OLD.status = 'signing' AND NEW.status IN ('queued', 'broadcast', 'failed')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirming', 'confirmed', 'failed')) OR
        (OLD.status = 'confirming' AND NEW.status IN ('confirmed', 'failed')) OR
        -- Version 31: every account-model family proves its own absence. The
        -- three read different sidecars and are exclusive by construction, each
        -- requiring an intent of its own family.
        (OLD.status = 'broadcast' AND NEW.status = 'queued' AND (
         public.xrpl_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) OR
         public.solana_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) OR
         public.tron_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id))) OR
        -- A queued XRPL withdrawal may follow its own transaction onto the
        -- chain, and only the exact hash it signed.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.signed_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.tx_hash
                -- Migration 68's guard, reproduced. A reverted row is not a
                -- landing; dropping this here would silently widen the XRPL
                -- lane while adding the Bitcoin one.
                AND landed.state <> 'reverted'
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.protocol = 'xrpl'
                AND signed.tx_hash = NEW.tx_hash)) OR
        -- And so may a queued Bitcoin withdrawal, over any of its own intents:
        -- they all spend one reservation, so they name one payment.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.bitcoin_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.txid
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.txid = NEW.tx_hash
                AND landed.state <> 'reverted')) OR
        -- And over the confirmed transaction that spent its coins and paid its destination, which the spent-coins door
        -- confirms it on. With none the comparison is NULL, which would leave this whole test NULL and admit anything.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND
         COALESCE(NEW.tx_hash = public.bitcoin_payout_paid_by(OLD.id, OLD.blockchain_id), FALSE)) OR
        outcome_changed
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

DROP FUNCTION public.evm_payout_holds_a_live_nonce(uuid);

COMMIT;
