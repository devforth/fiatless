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

-- Where the scanner stood when the node first called the coin missing; reserving the coin clears it.
ALTER TABLE public.bitcoin_utxos ADD COLUMN node_missing_since_position bigint;

-- The confirmed transaction, none of the payout's versions and not paying its destination, that spent one of its
-- coins, so none of them can land; NULL when there is none.
CREATE FUNCTION public.bitcoin_payout_coin_spender(checked_withdrawal_id uuid, checked_blockchain_id uuid)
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
       -- A version altered in flight keeps its outputs: one that pays the destination its amount is this payout.
       AND public.withdrawal_transfer_movement(checked_withdrawal_id, spender.id) IS DISTINCT FROM 'paid';
$$;

GRANT EXECUTE ON FUNCTION public.bitcoin_payout_coin_spender(uuid, uuid) TO fiatless_runtime;

-- A payout's coins go back once one of them went to another transaction, as a consolidation's do.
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
    IF FOUND AND public.bitcoin_payout_coin_spender(NEW.withdrawal_id, NEW.blockchain_id) IS NULL THEN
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

-- A payout hold goes back for coins spent elsewhere only on that proof, as one for a consumed nonce does.
CREATE FUNCTION public.reject_unproven_coins_spent_elsewhere_release() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF public.bitcoin_payout_coin_spender(NEW.withdrawal_id, NEW.blockchain_id) IS NULL THEN
        RAISE EXCEPTION 'a payout hold is released for coins spent elsewhere only once a confirmed transaction that is none of its versions spent one of its coins'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER withdrawal_reservations_coins_spent_elsewhere_guard
    BEFORE UPDATE ON public.withdrawal_reservations
    FOR EACH ROW
    WHEN (OLD.status = 'active' AND NEW.status = 'released' AND NEW.release_reason_code = 'coins_spent_elsewhere')
    EXECUTE FUNCTION public.reject_unproven_coins_spent_elsewhere_release();

COMMIT;
