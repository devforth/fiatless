BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $migration$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 67 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$migration$;

-- Migration 67 — a withdrawal destination is an OWNER, never a token account.
--
-- # The promise that could misroute money
--
-- Migration 6 admitted three destination types, and `token_account` existed for
-- exactly one caller: a Solana SPL withdrawal, where the API let a client say
-- "this address is already the derived token account, send straight to it".
--
-- Nothing downstream ever read that discriminator. `solanaoutbound` derives the
-- associated token account from (destination_address, mint) unconditionally, so
-- an address supplied AS a token account was used as the OWNER SEED for a
-- different derivation. The tokens then go to the associated token account of a
-- token account — an address nobody named, that nobody controls, and that no
-- amount of retrying recovers from. Every other check still passes: the owner
-- address is a valid 32-byte key, the mint is allowlisted, the signer re-derives
-- and agrees with itself, and the cluster happily creates the account and
-- credits it.
--
-- # Why the refusal belongs here and not only in the API validator
--
-- The Go validator gives the caller a clean 4xx and should keep doing so, but it
-- is one caller's courtesy. This is the statement that no row of this shape may
-- exist at all, which is the property the outbound lane's derivation actually
-- depends on. With `token_account` gone from the column, "the destination is an
-- owner address" stops being a convention the signing path assumes and becomes
-- something it can read off the schema.
--
-- V1 therefore has two destination kinds and both are owners: `address` for
-- Bitcoin, EVM, Tron, XRPL and native SOL, and `wallet_owner` for a Solana token
-- withdrawal. A future release that wants explicit token-account destinations
-- must re-admit the value AND teach the outbound loader to stop deriving, in
-- that order.
--
-- ADD CONSTRAINT validates the existing rows, so a database that already holds a
-- `token_account` withdrawal fails this migration loudly rather than carrying a
-- row the lane would misroute. That is the correct outcome: such a row has to be
-- resolved by an operator, not migrated past.

ALTER TABLE public.withdrawals
    DROP CONSTRAINT withdrawals_destination_type_check;
ALTER TABLE public.withdrawals
    ADD CONSTRAINT withdrawals_destination_type_check CHECK (
        destination_type IN ('address', 'wallet_owner')
    );

COMMENT ON COLUMN public.withdrawals.destination_type IS
    'The kind of OWNER address supplied: address for Bitcoin/EVM/Tron/XRPL and '
    'native SOL, wallet_owner for a Solana token withdrawal. Never a derived '
    'token account -- the outbound lane derives that itself from (owner, mint), '
    'so an already-derived account supplied here would seed a different one.';

COMMIT;
