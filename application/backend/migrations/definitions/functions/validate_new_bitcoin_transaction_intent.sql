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
    intent_protocol TEXT;
    intent_withdrawal UUID;
    intent_blockchain UUID;
    intent_asset UUID;
    intent_hash TEXT;
    withdrawal_asset UUID;
    asset_standard TEXT;
    reservation_network UUID;
    reservation_withdrawal UUID;
    reservation_purpose TEXT;
    reservation_status TEXT;
    reservation_inputs INTEGER;
    reservation_amount BIGINT;
    conflicting_intent UUID;
BEGIN
    SELECT intent.protocol, intent.withdrawal_id, intent.blockchain_id, intent.chain_asset_id, intent.tx_hash
      INTO intent_protocol, intent_withdrawal, intent_blockchain, intent_asset, intent_hash
      FROM public.signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Bitcoin transaction intent has no signed transaction intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'bitcoin' THEN
        RAISE EXCEPTION 'Bitcoin transaction intent must describe a bitcoin protocol intent, got %',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
       intent_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'Bitcoin transaction intent scope differs from its signed intent'
            USING ERRCODE = '23514';
    END IF;
    -- One transaction, one identity. If these could differ, the broadcast lane
    -- would watch for one hash while the signed bytes produced another, and a
    -- confirmed send would look forever unconfirmed.
    IF intent_hash IS DISTINCT FROM NEW.txid THEN
        RAISE EXCEPTION 'Bitcoin transaction intent txid % differs from its signed intent hash %',
            NEW.txid, intent_hash
            USING ERRCODE = '23514';
    END IF;

    -- Bitcoin has no token standard. A withdrawal of anything else on this chain
    -- is a provisioning error, and signing it would move a quantity of something
    -- that does not exist here.
    SELECT withdrawal.chain_asset_id INTO withdrawal_asset
      FROM public.withdrawals AS withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id;
    IF NOT FOUND OR withdrawal_asset IS DISTINCT FROM intent_asset THEN
        RAISE EXCEPTION 'Bitcoin transaction intent asset differs from its withdrawal'
            USING ERRCODE = '23514';
    END IF;
    SELECT asset.standard INTO asset_standard
      FROM public.chain_assets AS asset
     WHERE asset.id = withdrawal_asset
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Bitcoin transaction intent asset is missing'
            USING ERRCODE = '23503';
    END IF;
    IF asset_standard <> 'native' THEN
        RAISE EXCEPTION 'Bitcoin withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    SELECT reservation.blockchain_id, reservation.withdrawal_id, reservation.purpose, reservation.status, reservation.input_count, reservation.reserved_amount_sat
      INTO reservation_network, reservation_withdrawal, reservation_purpose, reservation_status, reservation_inputs, reservation_amount
      FROM public.bitcoin_utxo_reservations AS reservation
     WHERE reservation.id = NEW.reservation_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Bitcoin transaction intent references a reservation that does not exist'
            USING ERRCODE = '23503';
    END IF;
    -- Signing against a reservation that is not active means signing against
    -- coins this system no longer holds: either they were handed back to the
    -- selectable set, or they are already spent by something else.
    IF reservation_status <> 'active' THEN
        RAISE EXCEPTION 'Bitcoin transaction intent cannot use a % reservation', reservation_status
            USING ERRCODE = '23514';
    END IF;
    IF reservation_network IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'Bitcoin transaction intent and its reservation are on different networks'
            USING ERRCODE = '23514';
    END IF;
    IF reservation_purpose <> 'withdrawal' OR
       reservation_withdrawal IS DISTINCT FROM NEW.withdrawal_id THEN
        RAISE EXCEPTION 'Bitcoin transaction intent must use its own withdrawal''s reservation'
            USING ERRCODE = '23514';
    END IF;
    -- THE POINT OF THE WHOLE BINDING. The signed transaction must spend exactly
    -- the coins that were reserved, no more and no fewer. Spending fewer would
    -- leave coins held by a reservation whose totals describe a transaction
    -- nobody built; spending more would spend money this system never held.
    -- Neither would raise an error anywhere else.
    IF reservation_inputs IS DISTINCT FROM NEW.input_count OR
       reservation_amount IS DISTINCT FROM NEW.input_total_sat THEN
        RAISE EXCEPTION
            'Bitcoin transaction intent spends % sat over % inputs but its reservation holds % over %',
            NEW.input_total_sat, NEW.input_count, reservation_amount, reservation_inputs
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
