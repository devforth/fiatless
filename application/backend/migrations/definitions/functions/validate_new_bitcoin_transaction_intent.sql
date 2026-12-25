-- Rule: a Bitcoin payout intent binds its signed intent, its payout's asset and its own active reservation, spends
--   exactly the reserved coins, and a second intent spends the same coins.
-- Mechanism: row lock (shared) on the signed intent and the reservation, before the insert.
-- Without it: a payout could be signed twice over different coins and paid twice: a signed Bitcoin transaction
--   never expires.
CREATE OR REPLACE FUNCTION public.validate_new_bitcoin_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    conflicting_intent UUID;
BEGIN
    PERFORM 1
      FROM public.signed_transaction_intents AS signed
      JOIN public.chain_assets AS asset
        ON asset.id = signed.chain_asset_id AND asset.blockchain_id = signed.blockchain_id
      JOIN public.bitcoin_utxo_reservations AS reservation ON reservation.id = NEW.reservation_id
     WHERE signed.id = NEW.signed_transaction_intent_id
       AND signed.protocol = 'bitcoin'
       AND signed.withdrawal_id = NEW.withdrawal_id
       AND signed.blockchain_id = NEW.blockchain_id
       -- Under another hash the lane would watch for one transaction while the signed bytes are another.
       AND signed.tx_hash = NEW.txid
       AND asset.standard = 'native'
       AND reservation.status = 'active'
       AND reservation.purpose = 'withdrawal'
       AND reservation.withdrawal_id = NEW.withdrawal_id
       AND reservation.blockchain_id = NEW.blockchain_id
       AND reservation.input_count = NEW.input_count
       AND reservation.reserved_amount_sat = NEW.input_total_sat
       FOR SHARE OF signed, reservation;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'a Bitcoin payout signs exactly the coins its reservation holds'
            USING ERRCODE = '23514';
    END IF;

    -- THE SINGLE-SEND RULE, and it is Bitcoin's own.
    --
    -- A second intent for this withdrawal is safe only when it spends the same
    -- outpoints as the first: the chain then guarantees at most one of them can
    -- confirm. Because an intent is bound to a reservation and a withdrawal holds
    -- at most one active reservation, "same reservation" IS "same outpoints".
    --
    -- So a previous intent on a DIFFERENT reservation is refused unconditionally.
    -- There is no expiry arm here as there is for Tron, because a signed Bitcoin
    -- transaction never expires: its bytes stay valid for as long as its inputs
    -- are unspent, so no amount of waiting makes a second, disjoint transaction
    -- safe to sign.
    SELECT previous.signed_transaction_intent_id
      INTO conflicting_intent
      FROM public.bitcoin_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND previous.reservation_id IS DISTINCT FROM NEW.reservation_id
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'withdrawal % already has signed intent % over different coins; a signed Bitcoin transaction never expires, so its coins must be spent before another set may be signed',
            NEW.withdrawal_id, conflicting_intent
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_bitcoin_transaction_intent() IS
    'Rule: a Bitcoin payout intent binds its signed intent, its payout''s asset and its own active reservation, '
    'spends exactly the reserved coins, and a second intent spends the same coins. Mechanism: row lock (shared) on '
    'the signed intent and the reservation, before the insert. Without it: a payout could be signed twice over '
    'different coins and paid twice: a signed Bitcoin transaction never expires.';

REVOKE ALL ON FUNCTION public.validate_new_bitcoin_transaction_intent() FROM PUBLIC;

-- Rule: a Bitcoin payout intent binds its signed intent, its payout's asset and its own active reservation, spends
--   exactly the reserved coins, and a second intent spends the same coins.
-- Mechanism: row lock: BEFORE INSERT row trigger running validate_new_bitcoin_transaction_intent.
-- Without it: a payout could be signed twice over different coins and paid twice: a signed Bitcoin transaction
--   never expires.
CREATE OR REPLACE TRIGGER bitcoin_transaction_intents_validate BEFORE INSERT ON public.bitcoin_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_bitcoin_transaction_intent();
COMMENT ON TRIGGER bitcoin_transaction_intents_validate ON public.bitcoin_transaction_intents IS
    'Rule: a Bitcoin payout intent binds its signed intent, its payout''s asset and its own active reservation, '
    'spends exactly the reserved coins, and a second intent spends the same coins. Mechanism: row lock: BEFORE '
    'INSERT row trigger running validate_new_bitcoin_transaction_intent. Without it: a payout could be signed twice'
    ' over different coins and paid twice: a signed Bitcoin transaction never expires.';
