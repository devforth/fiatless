-- Rule: answers whether another transaction took a payout's nonce: a kept proof at a canonical confirmed block
--   below the followed reorg depth, while the payout's own bytes have not landed.
-- Mechanism: read only: a helper the reservation and allocation checks call.
-- Without it: a payout could be released and paid again while its own transaction can still confirm.
CREATE OR REPLACE FUNCTION public.evm_payout_nonce_consumed_elsewhere(checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text) RETURNS boolean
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

COMMENT ON FUNCTION public.evm_payout_nonce_consumed_elsewhere(checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text) IS
    'Rule: answers whether another transaction took a payout''s nonce: a kept proof at a canonical confirmed block '
    'below the followed reorg depth, while the payout''s own bytes have not landed. Mechanism: read only: a helper '
    'the reservation and allocation checks call. Without it: a payout could be released and paid again while its '
    'own transaction can still confirm.';

REVOKE ALL ON FUNCTION public.evm_payout_nonce_consumed_elsewhere(checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.evm_payout_nonce_consumed_elsewhere(checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text) TO fiatless_runtime;
