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
        -- Finding nothing has two very different causes and they must not be
        -- conflated.
        --
        -- Benign: this already ran and the constraint carries the Tron arm, so
        -- the NOT LIKE above excluded it. Nothing to do.
        --
        -- Not benign: migration 8's constraint was renamed, reshaped, or never
        -- applied. The ADD below is OUTSIDE this block and runs regardless, so
        -- returning quietly would leave the unrecognised restrictive constraint
        -- in place with the widened one added beside it. Both are enforced, the
        -- narrower still refuses every base58check address, and the migration
        -- reports success — Tron sweeps stay broken with nothing to say why.
        IF EXISTS (
            SELECT 1
              FROM pg_constraint AS constraint_row
              JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
             WHERE relation.relname = 'evm_account_nonce_states'
               AND constraint_row.contype = 'c'
               AND pg_get_constraintdef(constraint_row.oid)
                   LIKE '%T[1-9A-HJ-NP-Za-km-z]%'
        ) THEN
            RETURN;
        END IF;
        RAISE EXCEPTION
            'no EVM-only address CHECK found on evm_account_nonce_states to widen; migration 8''s ck_evm_account_nonce_states_address is missing or reshaped, and adding the widened constraint beside an unrecognised restrictive one would leave every Tron sweep signature refused'
            USING ERRCODE = '23514';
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

-- The post-condition, asserted rather than assumed.
--
-- The whole point of this migration is that evm_account_nonce_states stops
-- refusing base58check addresses. That is a property of ALL its CHECK
-- constraints together, not of the one added above — a surviving narrower
-- constraint would silently veto every Tron address while this file looks like
-- it did its job. Checking it here costs one catalog scan and turns "we believe
-- the DROP found the right constraint" into something the migration proves.
DO $$
DECLARE
    restrictive TEXT;
BEGIN
    SELECT constraint_row.conname INTO restrictive
      FROM pg_constraint AS constraint_row
      JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
     WHERE relation.relname = 'evm_account_nonce_states'
       AND constraint_row.contype = 'c'
       AND pg_get_constraintdef(constraint_row.oid) LIKE '%0x[0-9a-f]{40}%'
       AND pg_get_constraintdef(constraint_row.oid)
           NOT LIKE '%T[1-9A-HJ-NP-Za-km-z]%'
     LIMIT 1;
    IF restrictive IS NOT NULL THEN
        RAISE EXCEPTION
            'constraint % still restricts evm_account_nonce_states.address to EVM hex; Tron sweep signing would fail on its first durable write',
            restrictive
            USING ERRCODE = '23514';
    END IF;
END;
$$;
