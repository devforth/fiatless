-- Migration 41: a durable UTXO reservation lane for Bitcoin.
--
-- This is the Bitcoin analogue of the EVM nonce lane, and it exists for the same
-- reason: on an account-model chain two concurrent sends collide on a nonce, and
-- on a UTXO chain they collide on an OUTPOINT. Two transactions spending the same
-- outpoint are mutually exclusive on chain — one confirms, the other is invalid
-- forever — so a lane that lets both be signed has produced a withdrawal that can
-- never settle while its funds are already committed elsewhere.
--
-- # Why the legacy utxos table cannot be used
--
-- migrations/1 created `utxos` as a convenience cache, and every property that
-- matters here is missing:
--
--   * NO UNIQUE (txid, vout). The outpoint IS a UTXO's identity. Without that
--     constraint one coin can exist as two rows, and two withdrawals can each
--     "reserve" a different row for the same money. No amount of application
--     locking fixes a duplicated identity.
--   * NO blockchain_id, so mainnet and testnet coins share a namespace.
--   * NO state at all. Spending DELETES the row, which destroys the evidence
--     needed to reconcile a send whose outcome is unknown — exactly the case the
--     lane exists for.
--   * amount DECIMAL(38,18) for a chain whose amounts are integer satoshis.
--     A fractional satoshi is not a quantity Bitcoin can express, and rounding a
--     stored decimal at signing time is how an output ends up off by one.
--
-- The legacy table is left untouched; the legacy block parser still writes it.
-- Nothing in this migration reads it.
--
-- # The identity invariant
--
-- A UTXO carries its own reservation pointer rather than a join table. One
-- outpoint therefore has at most one reservation BY CONSTRUCTION — the column
-- cannot hold two values — instead of by a partial unique index that has to stay
-- in agreement with a parent's status. Reserving is a single conditional UPDATE,
-- so concurrent reservers resolve to exactly one winner in the database.
--
-- # What this migration deliberately does NOT do
--
-- It does not populate the set. bitcoin_utxos must be written by canonical
-- ingestion, and canonical Bitcoin ingestion does not exist yet. The provenance
-- columns are NOT NULL precisely so a UTXO cannot be inserted without saying
-- which block it was observed in — a reservation lane over a set of unknown
-- origin would be durable and wrong, which is worse than absent.

-- ── 1. The canonical UTXO set ──────────────────────────────────────────────

CREATE TABLE bitcoin_utxo_reservations (
    id                    UUID PRIMARY KEY,
    blockchain_id         UUID NOT NULL REFERENCES blockchains(id),
    project_id            UUID NOT NULL REFERENCES projects(id),
    -- The withdrawal this reservation serves. It is nullable because a
    -- consolidation sweep reserves outpoints with no withdrawal behind it.
    withdrawal_id         UUID REFERENCES withdrawals(id),
    purpose               VARCHAR(16) NOT NULL,
    status                VARCHAR(16) NOT NULL DEFAULT 'active',

    -- The lease, identical in shape to every other durable lane here: an owner,
    -- an expiry, and a fencing token that only ever increases.
    lease_owner           VARCHAR(255),
    lease_acquired_at     TIMESTAMPTZ(6),
    lease_expires_at      TIMESTAMPTZ(6),
    lease_fencing_token   BIGINT NOT NULL DEFAULT 0,

    -- Total value of the reserved outpoints, denormalised so a solvency check
    -- does not have to aggregate the join. It is validated against the sum by
    -- trigger, so it cannot drift.
    reserved_amount_sat   BIGINT NOT NULL DEFAULT 0,
    input_count           INTEGER NOT NULL DEFAULT 0,

    release_reason_code   VARCHAR(64),
    released_by           VARCHAR(255),
    terminal_at           TIMESTAMPTZ(6),
    created_by            VARCHAR(255) NOT NULL,
    created_at            TIMESTAMPTZ(6) NOT NULL DEFAULT clock_timestamp(),
    updated_at            TIMESTAMPTZ(6) NOT NULL DEFAULT clock_timestamp(),

    CONSTRAINT ck_bitcoin_utxo_reservations_purpose CHECK (
        purpose IN ('withdrawal', 'consolidation')
    ),
    CONSTRAINT ck_bitcoin_utxo_reservations_status CHECK (
        status IN ('active', 'consumed', 'released')
    ),
    -- A withdrawal reservation must name its withdrawal; a consolidation must
    -- not. Without this a withdrawal reservation could lose its link and become
    -- an unattributable hold on customer funds.
    CONSTRAINT ck_bitcoin_utxo_reservations_purpose_link CHECK (
        (purpose = 'withdrawal' AND withdrawal_id IS NOT NULL) OR
        (purpose = 'consolidation' AND withdrawal_id IS NULL)
    ),
    CONSTRAINT ck_bitcoin_utxo_reservations_lease CHECK (
        (
            status = 'active' AND lease_owner IS NOT NULL AND
            btrim(lease_owner) <> '' AND lease_acquired_at IS NOT NULL AND
            lease_expires_at IS NOT NULL AND lease_expires_at > lease_acquired_at
        ) OR (
            status <> 'active' AND lease_owner IS NULL AND
            lease_acquired_at IS NULL AND lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_bitcoin_utxo_reservations_terminal CHECK (
        (status = 'active' AND terminal_at IS NULL AND
         release_reason_code IS NULL AND released_by IS NULL) OR
        (status = 'consumed' AND terminal_at IS NOT NULL AND
         release_reason_code IS NULL AND released_by IS NULL) OR
        (status = 'released' AND terminal_at IS NOT NULL AND
         release_reason_code IS NOT NULL AND released_by IS NOT NULL)
    ),
    CONSTRAINT ck_bitcoin_utxo_reservations_fencing CHECK (lease_fencing_token >= 0),
    -- Satoshis are integers and the supply is finite. The upper bound is the
    -- whole supply, which no single reservation can exceed; it is stated so a
    -- corrupt sum is refused rather than signed.
    CONSTRAINT ck_bitcoin_utxo_reservations_amount CHECK (
        reserved_amount_sat >= 0 AND reserved_amount_sat <= 2100000000000000
    ),
    CONSTRAINT ck_bitcoin_utxo_reservations_inputs CHECK (
        input_count >= 0 AND
        (status <> 'active' OR input_count > 0) AND
        (input_count = 0) = (reserved_amount_sat = 0)
    )
);

-- At most ONE active reservation per withdrawal. A second would commit a second
-- set of coins to a payment already funded.
CREATE UNIQUE INDEX uq_bitcoin_utxo_reservations_active_withdrawal
    ON bitcoin_utxo_reservations (withdrawal_id)
    WHERE status = 'active' AND withdrawal_id IS NOT NULL;

CREATE INDEX idx_bitcoin_utxo_reservations_claim
    ON bitcoin_utxo_reservations (blockchain_id, status, lease_expires_at);

CREATE TABLE bitcoin_utxos (
    id                    UUID PRIMARY KEY,
    blockchain_id         UUID NOT NULL REFERENCES blockchains(id),

    -- THE OUTPOINT. This pair is the coin's identity on chain, and the unique
    -- index below is the single most important line in this migration.
    txid                  TEXT NOT NULL,
    vout                  INTEGER NOT NULL,

    address               TEXT NOT NULL,
    script_pubkey         BYTEA NOT NULL,
    amount_sat            BIGINT NOT NULL,

    -- Provenance. NOT NULL so a coin cannot enter the set without saying where
    -- it was seen; a reservation over coins of unknown origin is durable and
    -- wrong.
    observed_block_id     UUID NOT NULL REFERENCES chain_blocks(id),
    observed_position     BIGINT NOT NULL,
    chain_transaction_id  UUID NOT NULL REFERENCES chain_transactions(id),

    status                VARCHAR(16) NOT NULL DEFAULT 'available',
    -- The reservation pointer. One outpoint has at most one reservation because
    -- a column holds at most one value -- no join table, no partial index that
    -- can drift out of agreement with a parent's status.
    reserved_by_reservation_id UUID REFERENCES bitcoin_utxo_reservations(id),

    -- Set when the spending transaction is observed by canonical ingestion, not
    -- when it is broadcast. A broadcast that is never mined must leave the coin
    -- recoverable.
    spent_by_txid         TEXT,
    spent_at              TIMESTAMPTZ(6),

    created_at            TIMESTAMPTZ(6) NOT NULL DEFAULT clock_timestamp(),
    updated_at            TIMESTAMPTZ(6) NOT NULL DEFAULT clock_timestamp(),

    -- Bitcoin transaction ids are 32 bytes, and this deployment stores every
    -- chain's hashes 0x-prefixed and lowercase (see ADR 0010 section 1a). A
    -- second spelling of one outpoint would defeat the unique index below, which
    -- is the whole safety property.
    CONSTRAINT ck_bitcoin_utxos_txid CHECK (
        txid ~ '^0x[0-9a-f]{64}$' AND
        txid <> '0x0000000000000000000000000000000000000000000000000000000000000000'
    ),
    CONSTRAINT ck_bitcoin_utxos_spent_txid CHECK (
        spent_by_txid IS NULL OR spent_by_txid ~ '^0x[0-9a-f]{64}$'
    ),
    CONSTRAINT ck_bitcoin_utxos_vout CHECK (vout >= 0),
    CONSTRAINT ck_bitcoin_utxos_address CHECK (btrim(address) <> ''),
    CONSTRAINT ck_bitcoin_utxos_script CHECK (octet_length(script_pubkey) > 0),
    -- A zero-value output is not spendable economically and a negative one is
    -- not representable. The ceiling is the whole supply in satoshis.
    CONSTRAINT ck_bitcoin_utxos_amount CHECK (
        amount_sat > 0 AND amount_sat <= 2100000000000000
    ),
    CONSTRAINT ck_bitcoin_utxos_position CHECK (observed_position >= 0),
    CONSTRAINT ck_bitcoin_utxos_status CHECK (
        status IN ('available', 'reserved', 'spent')
    ),
    -- The pointer and the status are two spellings of one fact, so they are
    -- pinned to each other in BOTH directions. A reserved coin with no pointer
    -- is unreservable and invisible; an available coin WITH a pointer is
    -- double-spendable.
    CONSTRAINT ck_bitcoin_utxos_reservation_pairing CHECK (
        (status = 'reserved' AND reserved_by_reservation_id IS NOT NULL) OR
        (status <> 'reserved' AND reserved_by_reservation_id IS NULL)
    ),
    CONSTRAINT ck_bitcoin_utxos_spent_pairing CHECK (
        (status = 'spent' AND spent_by_txid IS NOT NULL AND spent_at IS NOT NULL) OR
        (status <> 'spent' AND spent_by_txid IS NULL AND spent_at IS NULL)
    )
);

-- THE INVARIANT. One outpoint, one row, per network.
CREATE UNIQUE INDEX uq_bitcoin_utxos_outpoint
    ON bitcoin_utxos (blockchain_id, txid, vout);

CREATE INDEX idx_bitcoin_utxos_selectable
    ON bitcoin_utxos (blockchain_id, status, amount_sat DESC, id)
    WHERE status = 'available';

CREATE INDEX idx_bitcoin_utxos_reservation
    ON bitcoin_utxos (reserved_by_reservation_id)
    WHERE reserved_by_reservation_id IS NOT NULL;

CREATE INDEX idx_bitcoin_utxos_address
    ON bitcoin_utxos (blockchain_id, address, status);

-- ── 2. The reservation must belong to the same network as its coins ────────

CREATE OR REPLACE FUNCTION public.assert_bitcoin_utxo_reservation_network()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    reservation_network UUID;
    reservation_status TEXT;
BEGIN
    IF NEW.reserved_by_reservation_id IS NULL THEN
        RETURN NEW;
    END IF;
    SELECT reservation.blockchain_id, reservation.status
      INTO reservation_network, reservation_status
      FROM public.bitcoin_utxo_reservations AS reservation
     WHERE reservation.id = NEW.reserved_by_reservation_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'bitcoin UTXO references a reservation that does not exist'
            USING ERRCODE = '23503';
    END IF;
    -- A coin reserved by another network's reservation would be selected by a
    -- signer holding the wrong chain's keys.
    IF reservation_network IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'bitcoin UTXO and its reservation are on different networks'
            USING ERRCODE = '23514';
    END IF;
    -- Pointing at a terminal reservation would make the coin permanently
    -- unavailable: nothing releases a reservation that is already terminal.
    IF reservation_status <> 'active' THEN
        RAISE EXCEPTION 'bitcoin UTXO cannot be reserved by a % reservation',
            reservation_status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_bitcoin_utxos_reservation_network
    BEFORE INSERT OR UPDATE ON bitcoin_utxos
    FOR EACH ROW EXECUTE FUNCTION public.assert_bitcoin_utxo_reservation_network();

-- ── 3. The reservation's totals must equal its coins ───────────────────────
--
-- DEFERRABLE INITIALLY DEFERRED, because a reservation and its coins are written
-- in the same transaction and neither ordering can satisfy an immediate check:
-- the reservation row must exist before a coin may point at it, and its totals
-- are only correct once every coin does.

CREATE OR REPLACE FUNCTION public.assert_bitcoin_reservation_totals()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    actual_count INTEGER;
    actual_amount BIGINT;
BEGIN
    IF NEW.status <> 'active' THEN
        RETURN NEW;
    END IF;
    SELECT count(*), COALESCE(sum(utxo.amount_sat), 0)
      INTO actual_count, actual_amount
      FROM public.bitcoin_utxos AS utxo
     WHERE utxo.reserved_by_reservation_id = NEW.id
       AND utxo.status = 'reserved';
    IF actual_count IS DISTINCT FROM NEW.input_count THEN
        RAISE EXCEPTION
            'bitcoin reservation claims % inputs but holds %',
            NEW.input_count, actual_count
            USING ERRCODE = '23514';
    END IF;
    -- The denormalised total is what a solvency check reads. If it could exceed
    -- the real sum, a withdrawal would be signed against coins that are not
    -- there; if it could fall short, change would be miscomputed and the
    -- difference paid to miners as fee.
    IF actual_amount IS DISTINCT FROM NEW.reserved_amount_sat THEN
        RAISE EXCEPTION
            'bitcoin reservation claims % sat but holds %',
            NEW.reserved_amount_sat, actual_amount
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE CONSTRAINT TRIGGER trg_bitcoin_reservation_totals
    AFTER INSERT OR UPDATE ON bitcoin_utxo_reservations
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION public.assert_bitcoin_reservation_totals();

-- ── 4. Lifecycle: what a reservation and a coin may become ─────────────────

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
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_bitcoin_utxos_lifecycle
    BEFORE UPDATE ON bitcoin_utxos
    FOR EACH ROW EXECUTE FUNCTION public.protect_bitcoin_utxo_lifecycle();

CREATE OR REPLACE FUNCTION public.protect_bitcoin_reservation_lifecycle()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.purpose IS DISTINCT FROM OLD.purpose OR
       NEW.created_by IS DISTINCT FROM OLD.created_by THEN
        RAISE EXCEPTION 'bitcoin reservation identity is immutable'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'active' AND NEW.status IN ('consumed', 'released')
    ) THEN
        RAISE EXCEPTION 'invalid bitcoin reservation status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    -- The fencing token only ever increases, and only while active. A token that
    -- could go backwards would let a stale worker's write land after a newer
    -- worker took over the same reservation.
    IF NEW.lease_fencing_token < OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'bitcoin reservation fencing token must not decrease'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status <> 'active' AND
       NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'a terminal bitcoin reservation cannot take a new lease'
            USING ERRCODE = '23514';
    END IF;

    -- Totals are fixed once the coins are attached. Growing them later would let
    -- a reservation claim value it never held.
    IF OLD.status = 'active' AND NEW.status = 'active' AND (
        NEW.reserved_amount_sat IS DISTINCT FROM OLD.reserved_amount_sat OR
        NEW.input_count IS DISTINCT FROM OLD.input_count
    ) THEN
        RAISE EXCEPTION 'bitcoin reservation totals are fixed while it is active'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_bitcoin_reservations_lifecycle
    BEFORE UPDATE ON bitcoin_utxo_reservations
    FOR EACH ROW EXECUTE FUNCTION public.protect_bitcoin_reservation_lifecycle();

-- ── 5. Releasing a reservation must free its coins ─────────────────────────
--
-- Deferred, so the two writes may happen in either order within a transaction.

CREATE OR REPLACE FUNCTION public.assert_bitcoin_reservation_release()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    still_held INTEGER;
BEGIN
    IF NEW.status = 'active' THEN
        RETURN NEW;
    END IF;
    SELECT count(*) INTO still_held
      FROM public.bitcoin_utxos AS utxo
     WHERE utxo.reserved_by_reservation_id = NEW.id;
    IF still_held > 0 THEN
        RAISE EXCEPTION
            'a % bitcoin reservation still holds % coins',
            NEW.status, still_held
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE CONSTRAINT TRIGGER trg_bitcoin_reservation_release
    AFTER UPDATE ON bitcoin_utxo_reservations
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION public.assert_bitcoin_reservation_release();

-- ── 6. Role grants ─────────────────────────────────────────────────────────

-- fiatless_runtime is the API/worker role that reserves and spends. There is no
-- fiatless_app role in this deployment; the roles are schema_owner, runtime,
-- sweep_writer and admin (migration 24).
GRANT SELECT, INSERT, UPDATE ON public.bitcoin_utxos TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON public.bitcoin_utxo_reservations TO fiatless_runtime;

-- The consolidation sweep runs under the sweep writer, which reads the set and
-- takes reservations but never mints coins: INSERT on bitcoin_utxos is
-- deliberately withheld, because only canonical ingestion may add a coin.
GRANT SELECT, UPDATE ON public.bitcoin_utxos TO fiatless_sweep_writer;
GRANT SELECT, INSERT, UPDATE ON public.bitcoin_utxo_reservations TO fiatless_sweep_writer;

-- NO fiatless_admin grant, deliberately. AdminForth exposes no Bitcoin UTXO
-- resource, and TestDatabaseRoleBoundaryMatchesAdminForthResources asserts that
-- the admin role can read EXACTLY what AdminForth surfaces -- least privilege,
-- checked rather than assumed. Granting read access a UI cannot use would widen
-- the blast radius of an AdminForth compromise for no benefit. Add the grant in
-- the same change that adds the resource, not before.
