-- Rule: an EVM nonce allocation is never deleted or reused, keeps its identity and fences, records its signed and
--   broadcast times once, ends immutable and is replaced only on proof below the followed reorg depth that another
--   transaction took its nonce.
-- Mechanism: re-check only, before the update or delete.
-- Without it: one nonce could be signed for twice, or a live payout's nonce handed on.
CREATE OR REPLACE FUNCTION public.protect_evm_nonce_allocation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM nonce allocations cannot be deleted or reused'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.nonce_state_id IS DISTINCT FROM OLD.nonce_state_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.nonce IS DISTINCT FROM OLD.nonce OR
       NEW.allocation_fencing_token IS DISTINCT FROM OLD.allocation_fencing_token OR
       NEW.withdrawal_fencing_token IS DISTINCT FROM OLD.withdrawal_fencing_token OR
       NEW.allocated_by IS DISTINCT FROM OLD.allocated_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM nonce allocation identity and fences are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('confirmed', 'replaced') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM nonce allocations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.signed_at IS NOT NULL AND NEW.signed_at IS DISTINCT FROM OLD.signed_at THEN
        RAISE EXCEPTION 'EVM nonce allocation signed timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.broadcast_at IS NOT NULL AND NEW.broadcast_at IS DISTINCT FROM OLD.broadcast_at THEN
        RAISE EXCEPTION 'EVM nonce allocation broadcast timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    -- Replaced only on a proof below the reorg depth the payout's scanner follows.
    IF NEW.status = 'replaced' AND OLD.status IS DISTINCT FROM 'replaced' AND NOT EXISTS (
        SELECT 1
          FROM public.signed_transaction_intents AS intent
         WHERE intent.evm_nonce_allocation_id = OLD.id
           AND intent.withdrawal_id = OLD.withdrawal_id
           AND public.evm_payout_nonce_consumed_elsewhere(OLD.blockchain_id, OLD.address, OLD.nonce, intent.tx_hash)
    ) THEN
        RAISE EXCEPTION 'an EVM nonce allocation is replaced only on proof that another transaction took its nonce'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'allocated' AND NEW.status IN ('signed', 'reconciliation_required')) OR
        (OLD.status = 'signed' AND NEW.status IN ('broadcast', 'reconciliation_required')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirmed', 'replaced', 'reconciliation_required')) OR
        (OLD.status = 'reconciliation_required' AND NEW.status IN ('signed', 'broadcast', 'confirmed', 'replaced'))
    ) THEN
        RAISE EXCEPTION 'invalid EVM nonce allocation status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_evm_nonce_allocation() IS
    'Rule: an EVM nonce allocation is never deleted or reused, keeps its identity and fences, records its signed '
    'and broadcast times once, ends immutable and is replaced only on proof below the followed reorg depth that '
    'another transaction took its nonce. Mechanism: re-check only, before the update or delete. Without it: one '
    'nonce could be signed for twice, or a live payout''s nonce handed on.';

REVOKE ALL ON FUNCTION public.protect_evm_nonce_allocation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_evm_nonce_allocation() TO fiatless_runtime;

-- Rule: an EVM nonce allocation is never deleted or reused, keeps its identity and fences, records its signed and
--   broadcast times once, ends immutable and is replaced only on proof below the followed reorg depth that another
--   transaction took its nonce.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_evm_nonce_allocation.
-- Without it: one nonce could be signed for twice, or a live payout's nonce handed on.
CREATE OR REPLACE TRIGGER evm_nonce_allocations_identity_guard BEFORE DELETE OR UPDATE ON public.evm_nonce_allocations FOR EACH ROW EXECUTE FUNCTION public.protect_evm_nonce_allocation();
COMMENT ON TRIGGER evm_nonce_allocations_identity_guard ON public.evm_nonce_allocations IS
    'Rule: an EVM nonce allocation is never deleted or reused, keeps its identity and fences, records its signed '
    'and broadcast times once, ends immutable and is replaced only on proof below the followed reorg depth that '
    'another transaction took its nonce. Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running '
    'protect_evm_nonce_allocation. Without it: one nonce could be signed for twice, or a live payout''s nonce '
    'handed on.';
