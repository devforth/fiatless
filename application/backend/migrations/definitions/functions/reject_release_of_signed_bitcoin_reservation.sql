-- Rule: a Bitcoin reservation signed by a payout intent is released only once its coins went to another spend or
--   paid the payout, and one signed by a sweep intent only once no version it signed can land.
-- Mechanism: reject, before the update that releases it.
-- Without it: coins a signed transaction spends could be reserved again and spent twice.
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
    IF FOUND AND public.bitcoin_payout_coin_spender(NEW.withdrawal_id, NEW.blockchain_id, FALSE) IS NULL
       AND public.bitcoin_payout_coin_spender(NEW.withdrawal_id, NEW.blockchain_id, TRUE) IS NULL THEN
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

COMMENT ON FUNCTION public.reject_release_of_signed_bitcoin_reservation() IS
    'Rule: a Bitcoin reservation signed by a payout intent is released only once its coins went to another spend or'
    ' paid the payout, and one signed by a sweep intent only once no version it signed can land. Mechanism: reject,'
    ' before the update that releases it. Without it: coins a signed transaction spends could be reserved again and'
    ' spent twice.';

REVOKE ALL ON FUNCTION public.reject_release_of_signed_bitcoin_reservation() FROM PUBLIC;

-- Rule: a Bitcoin reservation signed by a payout intent is released only once its coins went to another spend or
--   paid the payout, and one signed by a sweep intent only once no version it signed can land.
-- Mechanism: reject: BEFORE UPDATE row trigger running reject_release_of_signed_bitcoin_reservation.
-- Without it: coins a signed transaction spends could be reserved again and spent twice.
CREATE OR REPLACE TRIGGER bitcoin_utxo_reservations_block_signed_release BEFORE UPDATE ON public.bitcoin_utxo_reservations FOR EACH ROW EXECUTE FUNCTION public.reject_release_of_signed_bitcoin_reservation();
COMMENT ON TRIGGER bitcoin_utxo_reservations_block_signed_release ON public.bitcoin_utxo_reservations IS
    'Rule: a Bitcoin reservation signed by a payout intent is released only once its coins went to another spend or'
    ' paid the payout, and one signed by a sweep intent only once no version it signed can land. Mechanism: reject:'
    ' BEFORE UPDATE row trigger running reject_release_of_signed_bitcoin_reservation. Without it: coins a signed '
    'transaction spends could be reserved again and spent twice.';
