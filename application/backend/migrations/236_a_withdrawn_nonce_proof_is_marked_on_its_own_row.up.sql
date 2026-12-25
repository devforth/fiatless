BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 236 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- The dropped table's keys reach the blocks and the proofs. A transaction that takes them in another order may deadlock
-- with this one: fiatless migrate runs a file that loses a deadlock again.
LOCK TABLE public.chain_blocks, public.evm_nonce_consumption_proofs, public.evm_nonce_proof_retirements
    IN ACCESS EXCLUSIVE MODE;

ALTER TABLE public.evm_nonce_consumption_proofs ADD COLUMN retired_at timestamptz;
COMMENT ON COLUMN public.evm_nonce_consumption_proofs.retired_at IS
    'When a lower answer at a newer confirmed block showed this one wrong. A retired proof proves nothing: every reader '
    'leaves it out.';

-- An upgraded database still has the guard that refuses every change of a proof; a new one has none yet.
ALTER TABLE public.evm_nonce_consumption_proofs DISABLE TRIGGER USER;
UPDATE public.evm_nonce_consumption_proofs AS proof
   SET retired_at = retired.retired_at
  FROM public.evm_nonce_proof_retirements AS retired
 WHERE retired.proof_id = proof.id;
ALTER TABLE public.evm_nonce_consumption_proofs ENABLE TRIGGER USER;

DROP TABLE public.evm_nonce_proof_retirements;

GRANT UPDATE (retired_at) ON public.evm_nonce_consumption_proofs TO fiatless_runtime;

COMMIT;
