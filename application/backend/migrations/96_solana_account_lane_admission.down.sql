-- Migration 96 down — the account lane forgets Solana.
--
-- It REFUSES when a Solana nonce-state row exists. Restoring migration 35's
-- allowlist would leave a live row on a network the trigger no longer admits:
-- the row survives (a trigger fires on write, not on read), but every later
-- write to it — every signature from that address — is refused, and the address
-- lane it represents becomes unusable while still appearing in
-- active_evm_address_lanes. That is a mutex that blocks and never releases.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 96 down must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- evm_sweep_sessions FIRST, before the nonce-state table. Same order as the up
-- migration and as every other sweep migration: a downgrade that grabbed the
-- lane table before the sessions table would close a cycle with a live queue
-- writer and be killed as a deadlock rather than waiting.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_account_nonce_states IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1
          FROM public.evm_account_nonce_states AS state
          JOIN public.blockchains AS blockchain ON blockchain.id = state.blockchain_id
          JOIN public.chains AS chain ON chain.id = blockchain.chain_id
         WHERE chain.code = 'solana' OR chain.code ~ '^solana-[a-z0-9-]+$'
    ) THEN
        RAISE EXCEPTION 'refusing to downgrade: Solana account nonce states exist'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

-- Restated byte-for-byte from migration 35.
CREATE OR REPLACE FUNCTION validate_evm_nonce_state_network()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    chain_code TEXT;
BEGIN
    SELECT chain.code
      INTO chain_code
      FROM blockchains blockchain
      JOIN chains chain ON chain.id = blockchain.chain_id
     WHERE blockchain.id = NEW.blockchain_id;
    IF NOT FOUND OR NOT (
        chain_code IN ('ethereum', 'bsc', 'tron') OR
        chain_code ~ '^evm-[1-9][0-9]*$' OR
        chain_code ~ '^tron-[a-z0-9-]+$'
    ) THEN
        RAISE EXCEPTION 'account nonce state requires a supported EVM or Tron network'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMIT;
