-- Rule: a kept nonce answer is retired only by a lower answer at a newer canonical confirmed block, and a
--   retirement never changes.
-- Mechanism: re-check only, on insert, update and delete.
-- Without it: a proof that a nonce was taken could be withdrawn without a better answer.
CREATE OR REPLACE FUNCTION public.guard_evm_nonce_proof_retirement() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'a nonce proof retirement is evidence and never changes'
            USING ERRCODE = '55000';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM public.evm_nonce_consumption_proofs AS proof
          JOIN public.chain_blocks AS kept
            ON kept.id = proof.block_id
           AND kept.blockchain_id = proof.blockchain_id
           AND kept.position = proof.block_position
           AND kept.block_hash = proof.block_hash
           AND kept.status = 'canonical'
          JOIN public.chain_blocks AS newer
            ON newer.id = NEW.block_id
           AND newer.blockchain_id = proof.blockchain_id
           AND newer.position = NEW.block_position
           AND newer.block_hash = NEW.block_hash
           AND newer.status = 'canonical'
         WHERE proof.id = NEW.proof_id
           AND proof.blockchain_id = NEW.blockchain_id
           AND NEW.block_position > proof.block_position
           AND NEW.block_position <= public.evm_confirmed_position(proof.blockchain_id)
           AND NEW.account_nonce < proof.account_nonce
    ) THEN
        RAISE EXCEPTION 'a kept nonce answer is retired only by a lower one at a newer canonical block the chain has confirmed'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.guard_evm_nonce_proof_retirement() IS
    'Rule: a kept nonce answer is retired only by a lower answer at a newer canonical confirmed block, and a '
    'retirement never changes. Mechanism: re-check only, on insert, update and delete. Without it: a proof that a '
    'nonce was taken could be withdrawn without a better answer.';

REVOKE ALL ON FUNCTION public.guard_evm_nonce_proof_retirement() FROM PUBLIC;

-- Rule: a kept nonce answer is retired only by a lower answer at a newer canonical confirmed block, and a
--   retirement never changes.
-- Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running guard_evm_nonce_proof_retirement.
-- Without it: a proof that a nonce was taken could be withdrawn without a better answer.
CREATE OR REPLACE TRIGGER evm_nonce_proof_retirements_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evm_nonce_proof_retirements FOR EACH ROW EXECUTE FUNCTION public.guard_evm_nonce_proof_retirement();
COMMENT ON TRIGGER evm_nonce_proof_retirements_guard ON public.evm_nonce_proof_retirements IS
    'Rule: a kept nonce answer is retired only by a lower answer at a newer canonical confirmed block, and a '
    'retirement never changes. Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running '
    'guard_evm_nonce_proof_retirement. Without it: a proof that a nonce was taken could be withdrawn without a '
    'better answer.';
