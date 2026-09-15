BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 20 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 20 — the sweep lane's shared hash CHECKs stop pinning the EVM
-- spelling on four families.
--
-- Version 18 gave Tron its native spelling and moved the format rule into
-- pkg/chainhash. It changed the two CHECKs its author found -- the Tron
-- per-family intent table and outbound_canonical_reorg_cases -- and its own
-- header warns about exactly the failure it then shipped: "a CHECK that
-- demanded bare hex while a trigger compared against the 0x-prefixed intent
-- hash, leaving a sweep exit permanently unreachable". More CHECKs pin
-- `^0x[0-9a-f]{64}$` (or the 128-hex Solana variant) on tables that four
-- families share, so a Tron sweep is refused at its first write. The ones this
-- version changes are named at each ALTER below; they were found by following
-- the lane and re-running, not by grepping once, because each relaxation
-- revealed the next guard down:
--
--     signed intent  ->  transaction link  ->  reorg case  ->  broadcast attempt
--
-- Four evmsweep tests failed at the first. The rest were unreachable while it
-- stood, which is exactly why they were invisible.
--
-- ONE CLAIM IN VERSION 18 IS FALSE, and correcting it here rather than there is
-- deliberate: an applied migration is a historical record, and CHECKSUMS.txt
-- exists so that one cannot be edited. Version 18's header ends a paragraph
-- with "pkg/chainhash is now that writer for every family, with
-- TestOneSpellingPerProtocol pinning it". Neither half holds, and building on
-- it is what broke a lane while this version was being written:
--
--   * pkg/chainhash is adopted by EVM and Tron. Bitcoin, Solana and XRPL still
--     store the 0x-prefixed spelling their own writers emit --
--     internal/solanaoutbound emits "0x" + hex(signature) where chainhash
--     declares base58, internal/xrploutbound's NormalizeHash emits "0x" +
--     lowercase where chainhash declares bare uppercase, and
--     internal/historybackfill/bitcoin's bareHash() says outright that "the
--     canonical scanner stores 0x-prefixed hashes on every chain". Each
--     family's CHECK agrees with its writer, not with chainhash.
--   * TestOneSpellingPerProtocol tests that the PACKAGE accepts one spelling
--     per family. It never touches a writer, so it cannot pin adoption and
--     never did.
--
-- The package is not wrong to declare the native spellings -- that is the
-- direction, and version 18 delivered Tron's half of it. What was missing is
-- anything that says how far it has got.
-- TestChainhashAdoptionIsExactlyWhatTheSchemaEnforces (internal/schemaupgrade)
-- now compares every family's declared pattern against the CHECK the database
-- actually enforces and fails unless the converted set is exactly the one
-- written down, so converting the next family is a list to update rather than a
-- surprise to discover.
--
-- WHERE THE FORMAT IS ACTUALLY ANCHORED, read out of pg_catalog rather than
-- assumed. Each family's strict regex lives on its own intent table, and an
-- equality trigger carries that one value down the chain:
--
--   <family>_sweep_transaction_intents.transaction_hash   strict per-family CHECK
--        ^ validate_new_<family>_sweep_transaction_intent raises unless equal
--   evm_sweep_signed_transaction_intents.tx_hash          the shared row
--        v validate_new_evm_sweep_transaction_link raises unless equal
--   evm_sweep_transaction_links.tx_hash
--        v validate_new_evm_sweep_canonical_reorg_case raises unless equal
--   evm_sweep_canonical_reorg_cases.tx_hash
--
-- So for tron, solana and xrpl these three CHECKs are redundant: the format is
-- already guaranteed, one table up, by a constraint that names the family. For
-- EVM they are not redundant, because EVM has no per-family intent table --
-- `evm_sweep_signed_transaction_intents` IS the EVM one, by name and history --
-- and validate_new_evm_sweep_signed_intent checks protocol_identity, never the
-- hash. Relaxing all three to non-empty would therefore have left the EVM sweep
-- with no format guard at all; that is the regression this migration is
-- deliberately not making.

-- THE ONE TABLE THAT CAN BE FAMILY-CORRECT. It carries `protocol`
-- (ck_evm_sweep_signed_intents_protocol admits evm, tron, solana, xrpl), so an
-- arm per protocol is not the blind union version 18 rejected for
-- outbound_canonical_reorg_cases -- that table has no discriminator, and there
-- a union would have admitted a Tron hash written EVM-style. Here the EVM arm
-- constrains EVM and nothing else, and every other family defers to its anchor.
--
-- The EVM arm also drops the `^0x[0-9a-f]{128}$` alternative it used to carry.
-- That 64-byte form is a Solana signature, admitted here from before the
-- protocol column existed; an EVM transaction hash is 32 bytes and never
-- matched it.
ALTER TABLE evm_sweep_signed_transaction_intents
    DROP CONSTRAINT evm_sweep_signed_transaction_intents_tx_hash_check;

ALTER TABLE evm_sweep_signed_transaction_intents
    ADD CONSTRAINT evm_sweep_signed_transaction_intents_tx_hash_check
    CHECK (
        CASE protocol
            WHEN 'evm' THEN tx_hash ~ '^0x[0-9a-f]{64}$'
            ELSE btrim(tx_hash) <> ''
        END
    );

-- THE TWO THAT CANNOT. Neither carries a protocol column, so no CHECK on them
-- can be family-correct, and each holds a value an equality trigger has already
-- forced to match the intent's. Non-empty is what version 18 chose for
-- outbound_canonical_reorg_cases and chain_transactions.tx_hash for the same
-- reason: format is the writer's to guarantee, and it is guaranteed one table
-- up.
ALTER TABLE evm_sweep_transaction_links
    DROP CONSTRAINT evm_sweep_transaction_links_tx_hash_check;

ALTER TABLE evm_sweep_transaction_links
    ADD CONSTRAINT evm_sweep_transaction_links_tx_hash_check
    CHECK (btrim(tx_hash) <> '');

ALTER TABLE evm_sweep_canonical_reorg_cases
    DROP CONSTRAINT evm_sweep_canonical_reorg_cases_tx_hash_check;

ALTER TABLE evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT evm_sweep_canonical_reorg_cases_tx_hash_check
    CHECK (btrim(tx_hash) <> '');

-- THE FOURTH, found by following the lane rather than the grep. With the three
-- above relaxed, a Tron sweep reached its broadcast and was recorded
-- "ambiguous" -- signed, possibly sent, never settled -- because the accepted
-- arm of this constraint demands an EVM-spelled provider_reference. For Tron
-- that reference IS the intent's own hash (the node answers a broadcast with a
-- result code, not a transaction id, so the lane records the hash it signed),
-- and that hash is now bare.
--
-- Only the FORMAT leaves. What this constraint is really for -- that a started
-- attempt carries no result, an accepted one carries a reference and no error
-- code, and a rejected or ambiguous one carries an error code and no reference
-- -- is restated, and this is where it gets stronger rather than weaker.
--
-- THE NULL HOLE, which the old spelling had and nobody had noticed. A CHECK
-- passes when its expression evaluates to NULL, and `NULL ~ '^0x...'` is NULL,
-- not false. So `status = 'accepted'` with `provider_reference` NULL made the
-- accepted arm NULL, the other two arms false, and `false OR NULL OR false`
-- NULL -- admitted. The constraint read as "an accepted attempt carries a
-- reference" and enforced no such thing, which is the shape of a guard that is
-- worse than none: reconciliation reads that column to decide whether the
-- transaction is out there. The explicit IS NOT NULL turns the arm false
-- instead of unknown, so all three arms are false and the row is refused. The
-- same applies to safe_error_code on the rejected and ambiguous arm.
--
-- The reference's identity is pinned by
-- check_evm_sweep_broadcast_state_consistency, which compares it to the
-- intent's tx_hash; its format is pinned where every other family's is, at the
-- per-family intent table.
ALTER TABLE evm_sweep_broadcast_attempts
    DROP CONSTRAINT ck_evm_sweep_broadcast_attempts_result;

ALTER TABLE evm_sweep_broadcast_attempts
    ADD CONSTRAINT ck_evm_sweep_broadcast_attempts_result CHECK (
        (status = 'started' AND completed_at IS NULL
            AND provider_reference IS NULL AND safe_error_code IS NULL)
        OR (status = 'accepted' AND completed_at IS NOT NULL
            AND provider_reference IS NOT NULL AND btrim(provider_reference) <> ''
            AND safe_error_code IS NULL)
        OR (status IN ('rejected', 'ambiguous') AND completed_at IS NOT NULL
            AND provider_reference IS NULL
            AND safe_error_code IS NOT NULL
            AND safe_error_code ~ '^[a-z][a-z0-9_]{0,99}$')
    );

-- Each ALTER above validates every existing row, so a deployment holding a row
-- the new EVM arm refuses fails here rather than later. This proves the other
-- direction: that the constraints are the ones intended, since a typo in
-- a constraint name would have made the DROP fail but an ADD under a
-- misspelled name would sit there unenforced and unnoticed.
DO $proof$
DECLARE
    expected TEXT[] := ARRAY[
        'evm_sweep_signed_transaction_intents_tx_hash_check',
        'evm_sweep_transaction_links_tx_hash_check',
        'evm_sweep_canonical_reorg_cases_tx_hash_check',
        'ck_evm_sweep_broadcast_attempts_result'
    ];
    missing TEXT;
BEGIN
    SELECT string_agg(name, ', ') INTO missing
      FROM unnest(expected) AS name
     WHERE NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = name AND contype = 'c');
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'migration 20 did not install %', missing USING ERRCODE = '23514';
    END IF;

    -- And that the EVM arm really is strict: a bare-hex value must be refused
    -- for protocol 'evm' and admitted for 'tron'. Asked of the constraint text
    -- rather than by writing rows, because every column of these tables is NOT
    -- NULL and a probe row would need a valid sweep item, leg and nonce.
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'evm_sweep_signed_transaction_intents_tx_hash_check'
           AND pg_get_constraintdef(oid) LIKE '%0x[0-9a-f]{64}%'
           AND pg_get_constraintdef(oid) LIKE '%btrim(tx_hash)%'
    ) THEN
        RAISE EXCEPTION 'the signed intent CHECK lost either its EVM arm or its fallback'
            USING ERRCODE = '23514';
    END IF;
END;
$proof$;

COMMIT;
