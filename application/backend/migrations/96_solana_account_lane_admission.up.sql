-- Migration 96 — the shared account lane admits Solana.
--
-- # What this closes
--
-- Migration 86 widened twenty address-shape CHECKs so a base58 pubkey could be
-- stored, including evm_account_nonce_states', and it changed
-- acquire_evm_address_lane_lock so the mutex admits the namespace. Both were
-- necessary. Neither is sufficient, because evm_account_nonce_states carries a
-- SECOND guard that is not a shape check at all:
-- validate_evm_nonce_state_network (migration 35) is a CHAIN-CODE ALLOWLIST, and
-- it names 'ethereum', 'bsc', 'tron', `evm-<n>` and `tron-<suffix>` and nothing
-- else.
--
-- A catalogue sweep for address shapes cannot find it — its text contains no
-- address, no burn constant and no namespace — which is exactly how migration 86
-- widened twenty constraints and left this one closed.
--
-- # Why it is the worst possible place for a refusal
--
-- upsertPreparationNonceState is the FIRST durable write on the signing path.
-- By the time it runs, the worker has claimed a lease, taken the advisory
-- address-lane lock, and resolved TWO signing keys. So the refusal arrives after
-- key material has been produced, rolls the whole transaction back, and the next
-- tick walks into the same wall — a lane that runs its full schedule,
-- consolidates nothing, and reports a constraint an operator cannot map to any
-- setting. The Tron lane hit this same shape of failure at this same statement
-- (internal/repositories/nonce_state_tron_shape_test.go is that regression).
--
-- # It stays an ALLOWLIST
--
-- Widened, not relaxed. The row IS the address lane on every chain, and the lane
-- is what stops a withdrawal and a consolidation signing from one address at
-- once; admitting an unknown chain code would register a lane for an address
-- whose shape nothing in this function has checked.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 96 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Sessions first, then the table this trigger guards. The sweep signing path
-- reaches evm_account_nonce_states through evm_sweep_sessions, so taking them in
-- the other order closes a cycle with a live writer.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_account_nonce_states IN ACCESS EXCLUSIVE MODE;

-- Everything except the two added arms is restated from migration 35 unchanged:
-- a CREATE OR REPLACE replaces the WHOLE body, so an omission here would delete
-- a guard rather than leave it alone.
--
-- The Solana arms mirror SolanaProfile.ChainCodePattern in
-- internal/evmsweep/protocol.go, which is the same literal the chain composes
-- its policy against. The two are the deployment's own naming, not the
-- protocol's — a CAIP-2 reference is a genesis-hash prefix and never appears in
-- a chain code — so keeping them equal is what stops a network that provisions
-- fine from being refused at its first signature.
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
        chain_code IN ('ethereum', 'bsc', 'tron', 'solana') OR
        chain_code ~ '^evm-[1-9][0-9]*$' OR
        chain_code ~ '^tron-[a-z0-9-]+$' OR
        chain_code ~ '^solana-[a-z0-9-]+$'
    ) THEN
        RAISE EXCEPTION 'account nonce state requires a supported EVM, Tron or Solana network'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMIT;
