-- Rule: a nonce consumption proof is evidence: written only at a canonical block the chain has confirmed, retired
--   once, never changed otherwise or deleted.
-- Mechanism: re-check only, on insert, update and delete. It asks no evidence for a retirement: the one writer,
--   RetireContradictedAnswers in Go, retires a proof only on a lower answer at a newer confirmed block.
-- Without it: a payout could be replaced on a proof that was later rewritten.
CREATE OR REPLACE FUNCTION public.guard_evm_nonce_consumption_proof() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.retired_at IS NULL AND NEW.retired_at IS NOT NULL
       AND to_jsonb(NEW) - 'retired_at' = to_jsonb(OLD) - 'retired_at' THEN
        RETURN NEW;
    END IF;
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'a nonce consumption proof is evidence: it is retired once and never changes'
            USING ERRCODE = '55000';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM public.chain_blocks AS block
         WHERE block.id = NEW.block_id
           AND block.blockchain_id = NEW.blockchain_id
           AND block.position = NEW.block_position
           AND block.block_hash = NEW.block_hash
           AND block.status = 'canonical'
    ) OR (NEW.block_position <= public.evm_confirmed_position(NEW.blockchain_id)) IS NOT TRUE THEN
        RAISE EXCEPTION 'a nonce is proven consumed only at a canonical block the chain has confirmed'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.guard_evm_nonce_consumption_proof() IS
    'Rule: a nonce consumption proof is evidence: written only at a canonical block the chain has confirmed, retired '
    'once, never changed otherwise or deleted. Mechanism: re-check only, on insert, update and delete. It asks no '
    'evidence for a retirement: the one writer, RetireContradictedAnswers in Go, retires a proof only on a lower answer '
    'at a newer confirmed block. Without it: a payout could be replaced on a proof that was later rewritten.';

REVOKE ALL ON FUNCTION public.guard_evm_nonce_consumption_proof() FROM PUBLIC;

-- Rule: a nonce consumption proof is evidence: written only at a canonical block the chain has confirmed, retired
--   once, never changed otherwise or deleted.
-- Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running
--   guard_evm_nonce_consumption_proof.
-- Without it: a payout could be replaced on a proof that was later rewritten.
CREATE OR REPLACE TRIGGER evm_nonce_consumption_proofs_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evm_nonce_consumption_proofs FOR EACH ROW EXECUTE FUNCTION public.guard_evm_nonce_consumption_proof();
COMMENT ON TRIGGER evm_nonce_consumption_proofs_guard ON public.evm_nonce_consumption_proofs IS
    'Rule: a nonce consumption proof is evidence: written only at a canonical block the chain has confirmed, retired '
    'once, never changed otherwise or deleted. Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger '
    'running guard_evm_nonce_consumption_proof. Without it: a payout could be replaced on a proof that was later '
    'rewritten.';
