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

-- A network's blocks below its window are pruned (scan.Retention), and each delete checks every key that names a
-- block: each reads by index. chain_sync_checkpoints holds one row a stream and needs none.
CREATE INDEX idx_bitcoin_utxos_observed_block ON public.bitcoin_utxos USING btree (observed_block_id);
CREATE INDEX idx_evm_nonce_consumption_proofs_block ON public.evm_nonce_consumption_proofs USING btree (block_id);
CREATE INDEX idx_evm_nonce_proof_retirements_block ON public.evm_nonce_proof_retirements USING btree (block_id);
CREATE INDEX idx_outbound_canonical_reorg_cases_former_block
    ON public.outbound_canonical_reorg_cases USING btree (former_inclusion_block_id);

COMMIT;
