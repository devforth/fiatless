BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 42 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Migration 42 — Bitcoin outbound signed intents.
--
-- The durable outbound skeleton is already chain-neutral and already names this
-- chain: withdrawals, withdrawal_reservations, signed_transaction_intents (whose
-- protocol CHECK has admitted 'bitcoin' since migration 8, with the nonce column
-- required to be NULL for every non-EVM protocol) and outbound_broadcast_attempts
-- all apply unchanged. What Bitcoin needs is the one thing it does differently,
-- and as with Tron it is the thing that makes a send safe.
--
-- # How the three chains prevent a double send, and why Bitcoin is its own case
--
--   EVM     A nonce. Two transactions from one account with the same nonce cannot
--           both be included, so re-signing at the same nonce is safe and an
--           ambiguous broadcast is resolved by reading the account's nonce state.
--
--   Tron    No nonce, but a reference block and an expiration are baked into the
--           signed bytes. Nothing on chain stops two signings from both landing,
--           so the database has to refuse the second — but once expiration passes
--           a transaction can never be included by anyone, which is a definitive
--           proof of no-send.
--
--   Bitcoin THE OUTPOINT IS THE NONCE, and it is enforced by the chain itself:
--           two transactions spending the same outpoint are mutually exclusive,
--           one confirms and the other is invalid forever. That is stronger than
--           Tron.
--
--           But a signed Bitcoin transaction HAS NO EXPIRATION. It stays valid
--           for as long as its inputs remain unspent — years, if nobody spends
--           them. So Bitcoin has no time-based proof of no-send at all, and the
--           Tron reasoning that "the window closed, therefore re-signing is safe"
--           has no analogue here.
--
-- Both halves of that shape the guards below.
--
-- Because the outpoint is the nonce, re-signing for a withdrawal is SAFE exactly
-- when the new transaction spends the same coins as the old one: the chain then
-- guarantees only one of them can confirm. Binding an intent to its RESERVATION
-- gives that for free, since a reservation is a fixed set of outpoints and a
-- withdrawal holds at most one active reservation.
--
-- Because there is no expiration, the converse is a real hazard: a reservation
-- whose transaction was signed can never safely have its coins handed back. The
-- signed bytes exist, and anyone holding them can broadcast them at any time. The
-- last section of this migration is what makes that unrepresentable rather than a
-- rule somebody has to remember.

-- ── 1. The signed parameters ───────────────────────────────────────────────

CREATE TABLE public.bitcoin_transaction_intents (
    signed_transaction_intent_id UUID PRIMARY KEY,
    withdrawal_id UUID NOT NULL,
    project_id UUID NOT NULL REFERENCES public.projects(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL REFERENCES public.blockchains(id) ON DELETE RESTRICT,

    -- THE BINDING. The exact set of outpoints this transaction spends, held
    -- durably before it was signed. Everything below is checked against it.
    reservation_id UUID NOT NULL
        REFERENCES public.bitcoin_utxo_reservations(id) ON DELETE RESTRICT,

    -- 0x-prefixed and lowercase, like every hash in this deployment. Note that
    -- this is the txid as this system spells it; a Bitcoin node will answer with
    -- bare hex, and admitting that second spelling would let one transaction
    -- exist under two identities.
    txid TEXT NOT NULL CHECK (txid ~ '^0x[0-9a-f]{64}$'),

    input_count INTEGER NOT NULL CHECK (input_count > 0),
    input_total_sat BIGINT NOT NULL,
    recipient_sat BIGINT NOT NULL,
    change_sat BIGINT NOT NULL,
    fee_sat BIGINT NOT NULL,

    recipient_script BYTEA NOT NULL CHECK (octet_length(recipient_script) > 0),
    -- NULL exactly when there is no change output. A leftover below the dust
    -- limit cannot be expressed as an output at all and goes to the miner, which
    -- is why change_sat = 0 is an ordinary outcome rather than an exact-change
    -- coincidence.
    change_script BYTEA CHECK (change_script IS NULL OR octet_length(change_script) > 0),

    fee_rate_sat_per_vbyte BIGINT NOT NULL CHECK (
        fee_rate_sat_per_vbyte > 0 AND fee_rate_sat_per_vbyte <= 100000
    ),
    estimated_vsize INTEGER NOT NULL CHECK (
        estimated_vsize > 0 AND estimated_vsize <= 100000
    ),
    lock_time BIGINT NOT NULL DEFAULT 0 CHECK (lock_time >= 0 AND lock_time <= 4294967295),

    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,

    -- THE VALUE IDENTITY. On a UTXO chain the fee is not a field in the
    -- transaction — it is the difference between the inputs and the outputs, and
    -- that difference is exactly what a miner takes. If these four numbers could
    -- disagree, the surplus would be paid out with no record of why.
    CONSTRAINT ck_bitcoin_transaction_intents_balance CHECK (
        input_total_sat = recipient_sat + change_sat + fee_sat
    ),
    CONSTRAINT ck_bitcoin_transaction_intents_amounts CHECK (
        recipient_sat > 0 AND change_sat >= 0 AND fee_sat > 0 AND
        input_total_sat > 0 AND input_total_sat <= 2100000000000000
    ),
    -- Change and its script are two spellings of one fact, pinned in both
    -- directions: a change amount with no script cannot be paid anywhere, and a
    -- script with no amount describes an output that does not exist.
    CONSTRAINT ck_bitcoin_transaction_intents_change_pairing CHECK (
        (change_sat = 0 AND change_script IS NULL) OR
        (change_sat > 0 AND change_script IS NOT NULL)
    ),
    -- At least the relay floor of 1 sat/vB. Below it a transaction is not slow,
    -- it is refused outright by every node it is offered to — and the send would
    -- report success.
    CONSTRAINT ck_bitcoin_transaction_intents_relay_floor CHECK (
        fee_sat >= estimated_vsize
    ),

    CONSTRAINT uq_bitcoin_transaction_intents_identity
        UNIQUE (signed_transaction_intent_id, withdrawal_id, blockchain_id),
    CONSTRAINT fk_bitcoin_transaction_intents_intent
        FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id)
        REFERENCES public.signed_transaction_intents(id, withdrawal_id, blockchain_id)
        ON DELETE RESTRICT
);

CREATE INDEX idx_bitcoin_transaction_intents_withdrawal
    ON public.bitcoin_transaction_intents (withdrawal_id, created_at DESC);
-- Recovery and the release guard below both look an intent up by its reservation.
CREATE INDEX idx_bitcoin_transaction_intents_reservation
    ON public.bitcoin_transaction_intents (reservation_id);

-- Signed parameters ARE the transaction. Editing any of them would describe a
-- different transaction than the bytes that were signed and possibly sent.
CREATE FUNCTION public.reject_bitcoin_transaction_intent_mutation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    RAISE EXCEPTION 'Bitcoin transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER bitcoin_transaction_intents_immutable
BEFORE UPDATE OR DELETE ON public.bitcoin_transaction_intents
FOR EACH ROW
EXECUTE FUNCTION public.reject_bitcoin_transaction_intent_mutation();

-- ── 2. An intent may only describe the coins that were reserved ────────────

CREATE FUNCTION public.validate_new_bitcoin_transaction_intent()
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
    intent_hash TEXT;
    withdrawal_asset UUID;
    asset_standard TEXT;
    reservation_network UUID;
    reservation_project UUID;
    reservation_withdrawal UUID;
    reservation_purpose TEXT;
    reservation_status TEXT;
    reservation_inputs INTEGER;
    reservation_amount BIGINT;
    conflicting_intent UUID;
BEGIN
    SELECT intent.protocol, intent.withdrawal_id, intent.project_id,
           intent.blockchain_id, intent.chain_asset_id, intent.tx_hash
      INTO intent_protocol, intent_withdrawal, intent_project,
           intent_blockchain, intent_asset, intent_hash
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
       intent_project IS DISTINCT FROM NEW.project_id OR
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

    SELECT reservation.blockchain_id, reservation.project_id, reservation.withdrawal_id,
           reservation.purpose, reservation.status, reservation.input_count,
           reservation.reserved_amount_sat
      INTO reservation_network, reservation_project, reservation_withdrawal,
           reservation_purpose, reservation_status, reservation_inputs,
           reservation_amount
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
    IF reservation_network IS DISTINCT FROM NEW.blockchain_id OR
       reservation_project IS DISTINCT FROM NEW.project_id THEN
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

CREATE TRIGGER bitcoin_transaction_intents_validate
BEFORE INSERT ON public.bitcoin_transaction_intents
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_bitcoin_transaction_intent();

-- ── 3. Signed coins cannot be handed back ──────────────────────────────────
--
-- This is the guard that has no counterpart on EVM or Tron, and it exists
-- because a signed Bitcoin transaction has no expiration.
--
-- Releasing a reservation returns its coins to the selectable set, where another
-- withdrawal may spend them. If a transaction over those coins was already
-- signed, its bytes are still valid and anyone holding them may broadcast at any
-- time. Both could then confirm — one spending the coins for withdrawal A, the
-- other having already spent them for withdrawal B — except that they cannot,
-- because they conflict; so one payment settles and the other is invalid forever
-- while its ledger entry says funded.
--
-- The only safe recovery is to make the coins genuinely unspendable by that
-- transaction: broadcast a conflicting spend of the same outpoints, wait for
-- canonical ingestion to observe it, and CONSUME the reservation. Consuming
-- stays available; only releasing is closed off.

CREATE FUNCTION public.reject_release_of_signed_bitcoin_reservation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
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
    IF FOUND THEN
        RAISE EXCEPTION
            'bitcoin reservation % was signed by intent % and cannot be released; a signed Bitcoin transaction never expires, so the coins must be observed spent and the reservation consumed instead',
            NEW.id, signed_intent
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER bitcoin_reservations_reject_signed_release
BEFORE UPDATE ON public.bitcoin_utxo_reservations
FOR EACH ROW
EXECUTE FUNCTION public.reject_release_of_signed_bitcoin_reservation();

-- ── 4. Role grants ─────────────────────────────────────────────────────────

-- The outbound worker inserts intents and reads them back. It never updates or
-- deletes one: the immutability trigger would refuse, and the grant not existing
-- means the attempt fails a step earlier and more legibly.
GRANT SELECT, INSERT ON public.bitcoin_transaction_intents TO fiatless_runtime;

-- NO fiatless_admin grant. AdminForth surfaces no Bitcoin intent resource, and
-- TestDatabaseRoleBoundaryMatchesAdminForthResources asserts the admin role reads
-- exactly what AdminForth exposes. Add the grant in the same change that adds the
-- resource, not before.

COMMIT;
