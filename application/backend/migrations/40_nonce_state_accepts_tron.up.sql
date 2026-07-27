-- Migration 40: the nonce-state cursor must accept a base58check address.
--
-- evm_account_nonce_states is the PARENT of evm_sweep_nonce_allocations, and
-- upsertPreparationNonceState writes it before anything else on the signing
-- path — it is literally the first durable write of every Tron sweep signature.
--
-- Migration 35 widened the CHILD's address shape for Tron
-- (ck_evm_sweep_nonce_allocations_address_shape) and left the parent's alone.
-- ck_evm_account_nonce_states_address, written in migration 8, still reads:
--
--     address ~ '^0x[0-9a-f]{40}$'
--
-- so every Tron sweep signature was refused with 23514 on its first insert,
-- inside the same transaction that had already resolved a signing key. The
-- error names an address CHECK on a table with "evm" and "nonce" in its name,
-- which is the least helpful place to be sent for a chain that has neither.
--
-- The shape is the same union migration 35 used, including the burn-address
-- exclusions. Deliberately NOT a permissive `address <> ''`: two spellings of
-- one identity in a UNIQUE (blockchain_id, address) cursor would let one
-- account hold two nonce states, which is exactly the split this table exists
-- to prevent.
--
-- Nothing about the EVM arm changes.

DO $$
DECLARE
    located TEXT;
BEGIN
    SELECT constraint_row.conname INTO located
      FROM pg_constraint AS constraint_row
      JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
     WHERE relation.relname = 'evm_account_nonce_states'
       AND constraint_row.contype = 'c'
       AND pg_get_constraintdef(constraint_row.oid) LIKE '%0x[0-9a-f]{40}%'
       AND pg_get_constraintdef(constraint_row.oid) NOT LIKE '%T[1-9A-HJ-NP-Za-km-z]%';
    IF located IS NULL THEN
        -- Already widened, or never present. Either way there is nothing to do,
        -- and failing here would make the migration non-idempotent.
        RETURN;
    END IF;
    EXECUTE format(
        'ALTER TABLE public.evm_account_nonce_states DROP CONSTRAINT %I', located);
END;
$$;

ALTER TABLE public.evm_account_nonce_states
    ADD CONSTRAINT ck_evm_account_nonce_states_address CHECK (
        (
            address ~ '^0x[0-9a-f]{40}$' AND
            address <> '0x0000000000000000000000000000000000000000'
        ) OR (
            address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$' AND
            address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'
        )
    );
