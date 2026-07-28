BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 100 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Migration 100 — the Bitcoin UTXO lane can reach history imported BELOW its
-- high-water mark.
--
-- # The hole this closes
--
-- bitcoin_utxos is materialised by internal/bitcoinutxo, which walks
-- bitcoin_utxo_ingestion_cursors.next_position forward over confirmed
-- canonical transactions. Migration 43 made that cursor strictly monotonic, on
-- purpose and correctly: a cursor that can be rewound can be reset to zero by a
-- buggy caller and re-walk the whole chain on every cycle, presenting as a lane
-- that never catches up with no error anywhere.
--
-- Historical import breaks the assumption underneath that design. The wallet
-- history backfill lane (internal/historybackfill/bitcoin) writes canonical
-- transactions at the height they were MINED, which for a pre-cutover deposit
-- address is far below wherever the live scanner — and therefore this cursor —
-- has already reached. Those rows confirm normally and are then never examined:
-- next_position is already past them and may not go back.
--
-- The result is the worst shape this project keeps paying for. The wallet
-- reaches history_sync_status = 'completed', its balance is credited from
-- chain_effects, every operator surface says the address is synchronised — and
-- bitcoin_utxos holds none of its outpoints, so no withdrawal and no
-- consolidation can spend a satoshi of it. A UTXO chain cannot spend a balance;
-- it spends outpoints. A history import that cannot produce them leaves money
-- visible and unspendable, with nothing failing.
--
-- # Why a second, trailing cursor rather than a rewind
--
-- next_position keeps its meaning exactly: the high-water mark, nothing above
-- it has ever been examined, and it still may only move forward. The new
-- column is a TRAILING position that is allowed to be pulled back, and the
-- range [replay_position, next_position) is "imported history this lane still
-- owes the coin set".
--
-- Splitting them is what keeps migration 43's guarantee intact while making the
-- lane reachable: a caller that resets the trailing cursor to zero costs one
-- bounded re-walk of positions that actually hold confirmed transactions —
-- which is idempotent, since creations are ON CONFLICT DO NOTHING against the
-- outpoint unique index and a spend is a conditional UPDATE — and cannot make
-- the lane forget how far it has read.
--
-- # Why the trailing cursor must be walked ASCENDING, and drained first
--
-- Esplora pages an address's history NEWEST FIRST, so the transaction that
-- SPENT a coin is imported before the transaction that CREATED it. Marking a
-- coin spent is an UPDATE that matches an existing row, so applying the spend
-- before the creation silently matches nothing and the coin is then created
-- `available` — a wallet appearing to hold coins it spent years ago, offered to
-- the signer as fundable money that does not exist.
--
-- Ascending order removes that failure by construction rather than by
-- agreement, and it is why the range is a POSITION RANGE rather than a set of
-- queued positions: pulling the trailing cursor back to the oldest imported
-- height re-covers every height above it too, so a creation discovered after
-- its own spend was already replayed still ends with the spend applied on top.
-- The same argument is why internal/bitcoinutxo drains this range to empty
-- before it advances next_position again: the high-water lane would otherwise
-- apply a spend at a position the trailing lane has not created the coin for
-- yet.

ALTER TABLE public.bitcoin_utxo_ingestion_cursors
    ADD COLUMN replay_position BIGINT NOT NULL DEFAULT 0;

-- Existing deployments have examined everything below next_position through the
-- live lane already, so they owe nothing. Defaulting to 0 instead would order a
-- full re-walk on deploy — harmless but pointless work, and it would make the
-- "outstanding replay" signal meaningless on every existing row.
UPDATE public.bitcoin_utxo_ingestion_cursors
   SET replay_position = next_position;

-- The trailing cursor may never lead. It is only ever pulled BACK from
-- next_position (LEAST) and pushed forward to at most next_position, so a row
-- that violates this was written by something that misunderstood which of the
-- two is the high-water mark — and a trailing cursor above the high-water would
-- name a range that skips positions nothing has examined.
ALTER TABLE public.bitcoin_utxo_ingestion_cursors
    ADD CONSTRAINT ck_bitcoin_utxo_cursors_replay CHECK (
        replay_position >= 0 AND replay_position <= next_position
    );

COMMENT ON COLUMN public.bitcoin_utxo_ingestion_cursors.replay_position IS
    'Trailing cursor: positions in [replay_position, next_position) hold imported history whose outpoints are not materialised yet. Pulled back by the Bitcoin history page writer, walked ascending to next_position by the UTXO ingester before it advances the high-water mark.';

-- No new GRANT. Migration 43 granted SELECT, INSERT and UPDATE on the table to
-- fiatless_runtime, and a table-level UPDATE covers columns added later — this
-- lane's two writers (the ingester and the history page writer) both run as
-- that role.

COMMIT;
