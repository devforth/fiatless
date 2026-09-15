BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 18 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 18 — a Tron transaction hash is spelled the way Tron spells it.
--
-- Every chain's hashes were stored as "0x" + lowercase hex, including the four
-- chains that do not write them that way. Tron's own API, Tronscan and every
-- support ticket use bare lowercase hex, so the stored value matched nothing an
-- operator could paste anywhere, and each boundary that met the outside world
-- paid for a translation: internal/historybackfill/bitcoin/adapter.go still
-- carries a bareHash() helper for exactly this reason, and the console had to
-- re-spell a hash per family to build an explorer link. A translation that is
-- missing at one of those boundaries does not raise -- it reads as "not found".
--
-- The rule this replaces was "one spelling everywhere". The rule now is "one
-- spelling per protocol, decided in one place": pkg/chainhash. It emits exactly
-- one form per family and parses liberally, so a transaction still cannot be
-- stored under two identities, and the CHECK below is built from the same
-- pattern the writer uses -- TestPatternAndWriterAgree fails if they diverge.
--
-- That divergence is the whole risk here, and it has happened before:
-- docs/adr/0010-chain-neutral-sweep-lane.md records a CHECK that demanded bare
-- hex while a trigger compared against the 0x-prefixed intent hash, leaving a
-- sweep exit permanently unreachable. Note what is NOT changed below for that
-- reason: validate_new_tron_sweep_transaction_intent compares this column to
-- signed_transaction_intents.tx_hash, and validate_signed_transaction_intent
-- constrains that column's format only inside its `protocol = 'evm'` arm. A
-- Tron row was always free-form there, so the two sides move together and
-- neither needs a second edit.
--
-- This migration carries no data rewrite. Tron rows already stored under the
-- old spelling are purged and re-scanned rather than translated: the hash is
-- embedded in chain_events.event_key and chain_event_observations
-- .observation_key (both UNIQUE) and hashed into their content_hash digests,
-- which are a Go marshaller's output and cannot be recomputed in SQL. Re-derive
-- them from the chain instead of trying to rewrite them here.

ALTER TABLE tron_sweep_transaction_intents
    DROP CONSTRAINT tron_sweep_transaction_intents_transaction_hash_check;

ALTER TABLE tron_sweep_transaction_intents
    ADD CONSTRAINT tron_sweep_transaction_intents_transaction_hash_check
    CHECK (
        transaction_hash ~ '^[0-9a-f]{64}$'
        AND transaction_hash <> repeat('0', 64)
    );

-- The zero arm is kept: a node that answers "no such transaction" with the zero
-- hash would otherwise have every such answer collide on one row.

-- outbound_canonical_reorg_cases is shared by all five families and carries no
-- protocol discriminator, so no CHECK on it can be family-correct. The old one
-- pinned the EVM spelling for every family, which is why a Tron reorg case is
-- refused the moment Tron stops spelling hashes EVM's way.
--
-- The alternative -- a union of all five native spellings -- is worse than
-- none: it would admit a Tron hash written EVM-style, which is precisely the
-- "one transaction, two identities" failure the format rule exists to stop,
-- while reading like a constraint that prevents it.
--
-- So this column follows the two authoritative ones. chain_transactions.tx_hash
-- has only ever been CHECKed non-empty, and former_inclusion_block_hash on this
-- same table likewise: format is the writer's to guarantee, and pkg/chainhash
-- is now that writer for every family, with TestOneSpellingPerProtocol pinning
-- it. The strict per-family regexes stay where the table names one family and a
-- reviewer can read them: the bitcoin_* tables and the three
-- <family>_sweep_transaction_intents tables.
ALTER TABLE outbound_canonical_reorg_cases
    DROP CONSTRAINT outbound_canonical_reorg_cases_tx_hash_check;

ALTER TABLE outbound_canonical_reorg_cases
    ADD CONSTRAINT outbound_canonical_reorg_cases_tx_hash_check
    CHECK (btrim(tx_hash) <> '');

DO $verify$
DECLARE
    stale_rows BIGINT;
BEGIN
    SELECT count(*) INTO stale_rows
      FROM tron_sweep_transaction_intents
     WHERE transaction_hash !~ '^[0-9a-f]{64}$';
    IF stale_rows > 0 THEN
        RAISE EXCEPTION 'migration 18 left % Tron sweep intent hashes in the old spelling', stale_rows;
    END IF;
END;
$verify$;

COMMIT;
