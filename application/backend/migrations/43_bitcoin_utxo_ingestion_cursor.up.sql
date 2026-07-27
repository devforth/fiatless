BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 43 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Migration 43 — the Bitcoin UTXO ingestion cursor.
--
-- Migration 41 created the UTXO set and deliberately did not populate it: the
-- provenance columns are NOT NULL so a coin cannot exist without saying which
-- block and transaction it came from. This is the cursor for the lane that fills
-- it, and it is one row per network.
--
-- # Why this lane runs off CONFIRMATION rather than off block ingestion
--
-- A coin enters the set only when its transaction reaches state='confirmed',
-- never when its block is first scanned. That single choice does two things:
--
--   1. It removes reorg reversal from this lane entirely. A block reorged out
--      before it reached the confirmation policy's depth never created a coin, so
--      there is nothing to un-create and nothing to un-spend. The alternative —
--      materialising coins at ingestion — would need every creation and every
--      spend reversed on rewind, with the added hazard that the coin may by then
--      be RESERVED or already signed, which is not a state a reversal can undo.
--
--   2. It closes a hole in the reservation lane. Reserve selects any coin with
--      status='available' and does not look at depth, so an unconfirmed coin
--      would be spendable the moment it was seen. Gating entry on confirmation
--      makes "in the set" and "safe to spend" the same statement.
--
-- A reorg deeper than the confirmation policy is still possible, and it is still
-- the scanner's halt case (MaxReorgDepth) exactly as on every other chain. This
-- lane inherits that boundary rather than inventing a second one.
--
-- # Why a position high-water mark is enough
--
-- Materialising a transaction is idempotent — creations are ON CONFLICT DO
-- NOTHING against the outpoint unique index, and marking a coin spent is a
-- conditional UPDATE — so re-processing a block costs a little work and changes
-- nothing. The cursor therefore only has to never SKIP a block, which a
-- monotonic position guarantees. It does not have to be exact.

CREATE TABLE public.bitcoin_utxo_ingestion_cursors (
    blockchain_id UUID PRIMARY KEY REFERENCES public.blockchains(id) ON DELETE RESTRICT,

    -- The next inclusion position this lane will examine. Transactions are read
    -- at or above it, so 0 is the correct starting value and means "nothing
    -- examined yet".
    next_position BIGINT NOT NULL DEFAULT 0 CHECK (next_position >= 0),

    -- Observability only. A lane that is running but finding nothing looks
    -- exactly like a lane that is not running, and on this project that
    -- indistinguishability has been the expensive failure mode more than once.
    last_run_at TIMESTAMPTZ(6),
    coins_created BIGINT NOT NULL DEFAULT 0 CHECK (coins_created >= 0),
    coins_spent BIGINT NOT NULL DEFAULT 0 CHECK (coins_spent >= 0),

    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT clock_timestamp(),
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT clock_timestamp()
);

-- The cursor may only move FORWARD.
--
-- Rewinding it would re-examine blocks whose coins have since been reserved,
-- signed or spent. Materialising is idempotent so that would be survivable, but a
-- cursor that can go backwards is also a cursor that can be reset to zero by a
-- buggy caller and re-walk the whole chain on every cycle — which presents as a
-- lane that never catches up, with no error.
CREATE FUNCTION public.protect_bitcoin_utxo_cursor()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id THEN
        RAISE EXCEPTION 'bitcoin UTXO ingestion cursor identity is immutable'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.next_position < OLD.next_position THEN
        RAISE EXCEPTION
            'bitcoin UTXO ingestion cursor cannot move backwards, % -> %',
            OLD.next_position, NEW.next_position
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER bitcoin_utxo_ingestion_cursors_protect
BEFORE UPDATE ON public.bitcoin_utxo_ingestion_cursors
FOR EACH ROW
EXECUTE FUNCTION public.protect_bitcoin_utxo_cursor();

GRANT SELECT, INSERT, UPDATE ON public.bitcoin_utxo_ingestion_cursors TO fiatless_runtime;

-- NO fiatless_admin grant. AdminForth surfaces no Bitcoin UTXO resource, and
-- TestDatabaseRoleBoundaryMatchesAdminForthResources asserts the admin role reads
-- exactly what AdminForth exposes. Add the grant with the resource, not before.

COMMIT;
