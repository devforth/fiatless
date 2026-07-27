BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 54 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Migration 54 — one custody root per chain, enforced by the database.
--
-- wallet_meta carries the main wallet a chain's whole address space is derived
-- from, and wallets.index counts up from it. Nothing prevented a SECOND row for
-- the same blockchain: EnsureInit looked a row up by (blockchain_id,
-- main_wallet), so rotating a mnemonic simply missed the existing row and
-- inserted a new one. Indexing then restarted at 0 against a different seed,
-- and every address already handed to a customer stopped being derivable by
-- the running process — silently, at startup, with no error anywhere.
--
-- Migration 4 refuses duplicate (blockchain_id, main_wallet) PAIRS, which is a
-- different property: a rotated mnemonic produces a different main_wallet and
-- passes that check unharmed.
--
-- Reconciling two custody roots is an operator decision (which seed owns the
-- funds already received), so this migration refuses to guess: it fails if the
-- ambiguity already exists rather than deleting anyone's custody record.
DO $$
DECLARE
    ambiguous TEXT;
BEGIN
    SELECT string_agg(DISTINCT blockchain_id::TEXT, ', ')
      INTO ambiguous
      FROM wallet_meta
     GROUP BY blockchain_id
    HAVING COUNT(*) > 1;

    IF ambiguous IS NOT NULL THEN
        RAISE EXCEPTION
            'chains % already carry more than one wallet_meta custody root; an operator must decide which seed owns the received funds before this constraint can be applied',
            ambiguous
            USING ERRCODE = '23505';
    END IF;
END;
$$;

CREATE UNIQUE INDEX IF NOT EXISTS uq_wallet_meta_blockchain
    ON wallet_meta (blockchain_id);

-- Subsumed by the unique index above: a lookup by (blockchain_id, main_wallet)
-- is a lookup by blockchain_id followed by a filter on a single row.
DROP INDEX IF EXISTS idx_wallets_meta_blockchain_main_wallet;

COMMIT;
