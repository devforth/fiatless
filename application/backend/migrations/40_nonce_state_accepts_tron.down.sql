-- Reverts migration 40, narrowing the nonce-state address back to the EVM shape.
--
-- This REFUSES if any base58check nonce state exists, rather than dropping to a
-- constraint the stored rows violate. A row that survives a narrowing it does
-- not satisfy is worse than a failed migration: every later ALTER on the table
-- revalidates the constraint and fails somewhere unrelated.

DO $$
DECLARE
    non_evm_states BIGINT;
    located TEXT;
BEGIN
    SELECT count(*) INTO non_evm_states
      FROM public.evm_account_nonce_states
     WHERE address !~ '^0x[0-9a-f]{40}$';
    IF non_evm_states > 0 THEN
        RAISE EXCEPTION
            'cannot narrow the nonce-state address shape: % non-EVM nonce states exist',
            non_evm_states
            USING ERRCODE = '55000';
    END IF;

    SELECT constraint_row.conname INTO located
      FROM pg_constraint AS constraint_row
      JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
     WHERE relation.relname = 'evm_account_nonce_states'
       AND constraint_row.contype = 'c'
       AND pg_get_constraintdef(constraint_row.oid) LIKE '%T[1-9A-HJ-NP-Za-km-z]%';
    IF located IS NULL THEN
        RETURN;
    END IF;
    EXECUTE format(
        'ALTER TABLE public.evm_account_nonce_states DROP CONSTRAINT %I', located);
END;
$$;

ALTER TABLE public.evm_account_nonce_states
    ADD CONSTRAINT ck_evm_account_nonce_states_address CHECK (
        address ~ '^0x[0-9a-f]{40}$'
    );
