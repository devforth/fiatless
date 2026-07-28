BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 75 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Migration 75 — a spent Bitcoin coin records WHICH reservation spent it.
--
-- # The binding that was erased at spend time
--
-- `reserved_by_reservation_id` is the only link between a coin and the
-- reservation holding it, and migration 41 pins that pointer to the status:
--
--     (status = 'reserved' AND reserved_by_reservation_id IS NOT NULL) OR
--     (status <> 'reserved' AND reserved_by_reservation_id IS NULL)
--
-- so the statement that marks a coin `spent` MUST clear it. After the spend
-- nothing recorded which reservation the coin had been committed to.
--
-- Settlement needed exactly that fact and had no column to read it from, so its
-- claim query joined coins to the reservation on the NETWORK alone. Every spent
-- coin on the chain therefore counted as this reservation's, and the
-- one-transaction guard — which exists to catch coins taken by a transaction
-- this system did not sign — saw every Bitcoin spend the deployment had ever
-- made. The second withdrawal to settle was refused as an unrecognised spend,
-- and so was every one after it: one settlement per deployment, ever, with the
-- rest stranded in `broadcast` holding their ledger holds live.
--
-- # Why a column and not an inference
--
-- "This coin was spent under reservation X" is permanent evidence, and it is
-- only knowable at the moment of the spend — the pointer being cleared is the
-- last instant it exists. Deriving it afterwards from `spent_by_txid` would
-- answer a different question: a txid tells you WHICH transaction took the coin,
-- never whether that transaction was ours. Collapsing the two would erase the
-- distinction the guard is built on, since a foreign spend of a reserved coin
-- would look exactly like our own.
--
-- Nullable, because a coin may be spent while merely `available`: a co-signed
-- script can be spent by somebody else, and canonical ingestion records that
-- honestly rather than attributing it to a reservation that never held it.

ALTER TABLE public.bitcoin_utxos
    ADD COLUMN spent_by_reservation_id UUID
        REFERENCES public.bitcoin_utxo_reservations(id) ON DELETE RESTRICT;

-- The attribution belongs to a spend and to nothing else. An `available` or
-- `reserved` coin carrying one would claim a reservation had consumed money that
-- is still in the selectable set.
ALTER TABLE public.bitcoin_utxos
    ADD CONSTRAINT ck_bitcoin_utxos_spend_attribution CHECK (
        spent_by_reservation_id IS NULL OR status = 'spent'
    );

-- Settlement's whole read: the coins one reservation was spent under.
CREATE INDEX idx_bitcoin_utxos_spent_reservation
    ON public.bitcoin_utxos (spent_by_reservation_id)
    WHERE spent_by_reservation_id IS NOT NULL;

COMMENT ON COLUMN public.bitcoin_utxos.spent_by_reservation_id IS
    'The reservation this coin was spent under, carried over from reserved_by_reservation_id in the same statement that clears it; NULL for a coin spent outside any reservation.';

-- ── Backfill: recover the binding for spends already recorded ──────────────
--
-- An intent's txid names the transaction signed over ONE reservation's exact
-- outpoints (migration 42 binds the two), and a txid is unique per network, so a
-- spent coin whose spent_by_txid equals an intent's txid was spent under that
-- intent's reservation. This is recovery of evidence that existed at signing
-- time, not inference about a spend nobody signed: a coin taken by a foreign
-- transaction matches no intent and is correctly left NULL.
--
-- Without this, every Bitcoin withdrawal already stranded in `broadcast` stays
-- stranded after the deploy — the fix would only apply to spends observed from
-- here on.
UPDATE public.bitcoin_utxos AS coin
   SET spent_by_reservation_id = intent.reservation_id,
       updated_at = clock_timestamp()
  FROM public.bitcoin_transaction_intents AS intent
 WHERE coin.status = 'spent'
   AND coin.spent_by_reservation_id IS NULL
   AND intent.blockchain_id = coin.blockchain_id
   AND intent.txid = coin.spent_by_txid;

-- ── The evidence is write-once ─────────────────────────────────────────────
--
-- Migration 41's body, reproduced verbatim; only the final arm is new. A
-- settlement posts money against this attribution, so a later statement that
-- could re-point it at another reservation could move a confirmed payment's
-- evidence onto a different withdrawal. Clearing it is refused for the same
-- reason: the fact cannot stop being true.
CREATE OR REPLACE FUNCTION public.protect_bitcoin_utxo_lifecycle()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
BEGIN
    -- The outpoint is the identity and is immutable. Rewriting it would move a
    -- reservation onto a different coin without any status changing.
    IF NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.txid IS DISTINCT FROM OLD.txid OR
       NEW.vout IS DISTINCT FROM OLD.vout OR
       NEW.amount_sat IS DISTINCT FROM OLD.amount_sat OR
       NEW.script_pubkey IS DISTINCT FROM OLD.script_pubkey OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.observed_block_id IS DISTINCT FROM OLD.observed_block_id OR
       NEW.chain_transaction_id IS DISTINCT FROM OLD.chain_transaction_id THEN
        RAISE EXCEPTION 'bitcoin UTXO identity and value are immutable'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'available' AND NEW.status = 'reserved') OR
        (OLD.status = 'reserved'  AND NEW.status = 'available') OR
        (OLD.status = 'reserved'  AND NEW.status = 'spent') OR
        -- A coin can be spent while merely available: another party may control
        -- a co-signed script, and canonical ingestion is the authority on what
        -- actually happened regardless of what we reserved.
        (OLD.status = 'available' AND NEW.status = 'spent')
    ) THEN
        RAISE EXCEPTION 'invalid bitcoin UTXO status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    -- Spent is terminal. A spent coin returning to available would be offered
    -- to a signer as fundable money that no longer exists.
    IF OLD.status = 'spent' AND NEW.status <> 'spent' THEN
        RAISE EXCEPTION 'a spent bitcoin UTXO cannot be un-spent'
            USING ERRCODE = '23514';
    END IF;

    -- Which reservation spent the coin is settled the moment it is spent.
    IF OLD.spent_by_reservation_id IS NOT NULL AND
       NEW.spent_by_reservation_id IS DISTINCT FROM OLD.spent_by_reservation_id THEN
        RAISE EXCEPTION 'the reservation a spent bitcoin UTXO was spent under is immutable'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMIT;
