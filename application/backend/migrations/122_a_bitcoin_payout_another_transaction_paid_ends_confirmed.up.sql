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

-- The confirmed transaction, none of the payout's versions, that spent one of its coins and pays its destination the
-- amount: a version altered in flight, or the payout made by hand; NULL when there is none.
CREATE FUNCTION public.bitcoin_payout_paid_by(checked_withdrawal_id uuid, checked_blockchain_id uuid)
    RETURNS text
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT min(coin.spent_by_txid)
      FROM public.bitcoin_transaction_intents AS version
      JOIN public.bitcoin_utxos AS coin
        ON coin.spent_by_reservation_id = version.reservation_id
       AND coin.blockchain_id = version.blockchain_id
      JOIN public.chain_transactions AS spender
        ON spender.blockchain_id = coin.blockchain_id
       AND spender.tx_hash = coin.spent_by_txid
       AND spender.state = 'confirmed'
     WHERE version.withdrawal_id = checked_withdrawal_id
       AND version.blockchain_id = checked_blockchain_id
       AND NOT EXISTS (
           SELECT 1
             FROM public.bitcoin_transaction_intents AS own
            WHERE own.withdrawal_id = checked_withdrawal_id
              AND own.txid = coin.spent_by_txid)
       AND public.withdrawal_transfer_movement(checked_withdrawal_id, spender.id) = 'paid';
$$;

GRANT EXECUTE ON FUNCTION public.bitcoin_payout_paid_by(uuid, uuid) TO fiatless_runtime;

-- A payout another transaction paid is not one whose coins went elsewhere: it is confirmed, never failed.
CREATE OR REPLACE FUNCTION public.reject_unproven_coins_spent_elsewhere_release() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF public.bitcoin_payout_coin_spender(NEW.withdrawal_id, NEW.blockchain_id) IS NULL
       OR public.bitcoin_payout_paid_by(NEW.withdrawal_id, NEW.blockchain_id) IS NOT NULL THEN
        RAISE EXCEPTION 'a payout hold is released for coins spent elsewhere only once a confirmed transaction that is none of its versions spent one of its coins, and none paid its destination the amount'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

-- Its coins no transaction spent go back too.
CREATE OR REPLACE FUNCTION public.reject_release_of_signed_bitcoin_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    signed_intent UUID;
BEGIN
    IF NEW.status <> 'released' OR OLD.status = 'released' THEN
        RETURN NEW;
    END IF;
    SELECT intent.signed_transaction_intent_id INTO signed_intent
      FROM public.bitcoin_transaction_intents AS intent
     WHERE intent.reservation_id = NEW.id
     LIMIT 1;
    IF FOUND AND public.bitcoin_payout_coin_spender(NEW.withdrawal_id, NEW.blockchain_id) IS NULL
       AND public.bitcoin_payout_paid_by(NEW.withdrawal_id, NEW.blockchain_id) IS NULL THEN
        RAISE EXCEPTION
            'bitcoin reservation % was signed by intent % and cannot be released; a signed Bitcoin transaction never expires, so the coins must be observed spent and the reservation consumed instead',
            NEW.id, signed_intent
            USING ERRCODE = '55000';
    END IF;
    SELECT sweep_intent.id INTO signed_intent
      FROM public.bitcoin_sweep_intents AS sweep_intent
     WHERE sweep_intent.reservation_id = NEW.id
     LIMIT 1;
    IF FOUND AND NOT (
        -- Every version was handed to a node and refused, so no node holds its bytes.
        NOT EXISTS (
            SELECT 1 FROM public.bitcoin_sweep_intents AS version
             WHERE version.reservation_id = NEW.id
               AND (NOT EXISTS (SELECT 1 FROM public.bitcoin_sweep_broadcast_attempts AS sent
                                 WHERE sent.sweep_intent_id = version.id)
                    OR EXISTS (SELECT 1 FROM public.bitcoin_sweep_broadcast_attempts AS sent
                                WHERE sent.sweep_intent_id = version.id AND sent.status <> 'rejected')))
        -- Or a coin every version spends went to another transaction, so none can confirm.
        OR EXISTS (
            SELECT 1 FROM public.bitcoin_utxos AS coin
             WHERE coin.spent_by_reservation_id = NEW.id
               AND NOT EXISTS (SELECT 1 FROM public.bitcoin_sweep_intents AS version
                                WHERE version.reservation_id = NEW.id
                                  AND version.txid = coin.spent_by_txid))
    ) THEN
        RAISE EXCEPTION
            'bitcoin reservation % was signed by sweep intent % and cannot be released while a version it signed may still land',
            NEW.id, signed_intent
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

-- A queued payout follows the transaction that paid it onto the chain.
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

-- Its holds go back only once it is confirmed on that transaction, whose treasury movement the ledger then counts.
CREATE FUNCTION public.reject_unproven_paid_elsewhere_release() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
          FROM public.withdrawals AS withdrawal
          JOIN public.chain_transactions AS spender
            ON spender.id = withdrawal.chain_transaction_id
           AND spender.blockchain_id = withdrawal.blockchain_id
         WHERE withdrawal.id = NEW.withdrawal_id
           AND withdrawal.status = 'confirmed'
           AND spender.tx_hash = public.bitcoin_payout_paid_by(withdrawal.id, withdrawal.blockchain_id)) THEN
        RAISE EXCEPTION 'a payout hold is released as paid by another transaction only once the payout is confirmed on the confirmed transaction that spent its coins and paid its destination the amount'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER withdrawal_reservations_paid_by_another_transaction_guard
    BEFORE UPDATE ON public.withdrawal_reservations
    FOR EACH ROW
    WHEN (OLD.status = 'active' AND NEW.status = 'released' AND NEW.release_reason_code = 'paid_by_another_transaction')
    EXECUTE FUNCTION public.reject_unproven_paid_elsewhere_release();

COMMIT;
