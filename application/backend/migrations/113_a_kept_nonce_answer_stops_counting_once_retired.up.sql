BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- A kept nonce answer stops counting once a lower answer, read at a newer canonical block the chain has confirmed,
-- retires it: nonces only grow, so the newer answer is the current one. Nothing reads a retired answer.
CREATE TABLE public.evm_nonce_proof_retirements (
    proof_id uuid NOT NULL REFERENCES public.evm_nonce_consumption_proofs(id),
    blockchain_id uuid NOT NULL REFERENCES public.blockchains(id),
    block_id uuid NOT NULL,
    block_position bigint NOT NULL,
    block_hash text NOT NULL,
    account_nonce numeric NOT NULL,
    provider text NOT NULL,
    retired_by text NOT NULL,
    retired_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT evm_nonce_proof_retirements_pkey PRIMARY KEY (proof_id),
    CONSTRAINT fk_evm_nonce_proof_retirements_block
        FOREIGN KEY (block_id, blockchain_id) REFERENCES public.chain_blocks (id, blockchain_id),
    CONSTRAINT ck_evm_nonce_proof_retirements_answer CHECK (
        block_position >= 0 AND btrim(block_hash) <> '' AND account_nonce >= 0 AND
        trunc(account_nonce) = account_nonce),
    CONSTRAINT ck_evm_nonce_proof_retirements_observer CHECK (btrim(provider) <> '' AND btrim(retired_by) <> '')
);

ALTER TABLE public.evm_nonce_proof_retirements OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.guard_evm_nonce_proof_retirement() RETURNS trigger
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

ALTER FUNCTION public.guard_evm_nonce_proof_retirement() OWNER TO fiatless_schema_owner;

CREATE TRIGGER evm_nonce_proof_retirements_guard
    BEFORE INSERT OR UPDATE OR DELETE ON public.evm_nonce_proof_retirements
    FOR EACH ROW EXECUTE FUNCTION public.guard_evm_nonce_proof_retirement();

GRANT SELECT, INSERT ON public.evm_nonce_proof_retirements TO fiatless_runtime;

CREATE OR REPLACE FUNCTION public.evm_nonce_consumed_elsewhere(
    checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text
) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.evm_nonce_consumption_proofs AS proof
                 JOIN public.chain_blocks AS block
                   ON block.id = proof.block_id
                  AND block.blockchain_id = proof.blockchain_id
                  AND block.position = proof.block_position
                  AND block.block_hash = proof.block_hash
                  AND block.status = 'canonical'
                WHERE proof.blockchain_id = checked_blockchain_id
                  AND proof.address = lower(checked_address)
                  AND proof.nonce = checked_nonce
                  AND proof.block_position <= public.evm_confirmed_position(proof.blockchain_id)
                  AND NOT EXISTS (
                      SELECT 1 FROM public.evm_nonce_proof_retirements AS retired WHERE retired.proof_id = proof.id)
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.chain_transactions AS landed
                WHERE landed.blockchain_id = checked_blockchain_id
                  AND landed.tx_hash = own_tx_hash
                  AND landed.state <> 'reverted'
           );
$$;

CREATE OR REPLACE FUNCTION public.evm_payout_nonce_consumed_elsewhere(
    checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text
) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.evm_nonce_consumption_proofs AS proof
                 JOIN public.chain_blocks AS block
                   ON block.id = proof.block_id
                  AND block.blockchain_id = proof.blockchain_id
                  AND block.position = proof.block_position
                  AND block.block_hash = proof.block_hash
                  AND block.status = 'canonical'
                WHERE proof.blockchain_id = checked_blockchain_id
                  AND proof.address = lower(checked_address)
                  AND proof.nonce = checked_nonce
                  AND proof.followed_reorg_depth > 0
                  AND proof.block_position <= public.evm_nonce_proof_position(
                      proof.blockchain_id, proof.followed_reorg_depth)
                  AND NOT EXISTS (
                      SELECT 1 FROM public.evm_nonce_proof_retirements AS retired WHERE retired.proof_id = proof.id)
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.chain_transactions AS landed
                WHERE landed.blockchain_id = checked_blockchain_id
                  AND landed.tx_hash = own_tx_hash
                  AND landed.state <> 'reverted'
           );
$$;

COMMIT;
