BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 215 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Where each network's block prune stopped: a run reads the blocks that crossed its floor since, and a slice of the
-- blocks it kept, instead of every kept block. Named to sort after chain_blocks, the order the start-over door locks
-- in, which is the order a prune batch writes in.
CREATE TABLE public.chain_blocks_retention_cursors (
    blockchain_id uuid NOT NULL,
    examined_position bigint NOT NULL DEFAULT 0,
    examined_hash text NOT NULL DEFAULT '',
    swept_position bigint NOT NULL DEFAULT 0,
    swept_hash text NOT NULL DEFAULT '',
    kept bigint NOT NULL DEFAULT 0,
    sweep_kept bigint NOT NULL DEFAULT 0,
    CONSTRAINT chain_blocks_retention_cursors_pkey PRIMARY KEY (blockchain_id),
    CONSTRAINT ck_chain_blocks_retention_cursors_positions CHECK (examined_position >= 0 AND swept_position >= 0),
    CONSTRAINT ck_chain_blocks_retention_cursors_counts CHECK (kept >= 0 AND sweep_kept >= 0),
    CONSTRAINT fk_chain_blocks_retention_cursors_blockchain FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains (id) ON DELETE RESTRICT
);
COMMENT ON TABLE public.chain_blocks_retention_cursors IS
    'Where each network''s block prune stopped: it has read every block up to (examined_position, examined_hash), '
    'and kept counts those a stored row named; the sweep reads them again from (swept_position, swept_hash) and '
    'recounts kept at the end of each round. Only the prune writes it; it steers what a run reads, never what it may '
    'delete. Without a row the next run reads from the oldest block.';

GRANT SELECT, INSERT, UPDATE, DELETE ON public.chain_blocks_retention_cursors TO fiatless_runtime;

-- A NO ACTION key looks for another block with a deleted block's id and network before it checks its own rows; on
-- statistics taken while the network held a few blocks, that look read the network's whole index for each block a
-- prune deleted. RESTRICT refuses the same deletes without it, as the other keys to a block by id and network do.
ALTER TABLE public.evm_nonce_consumption_proofs
    DROP CONSTRAINT fk_evm_nonce_consumption_proofs_block,
    ADD CONSTRAINT fk_evm_nonce_consumption_proofs_block FOREIGN KEY (block_id, blockchain_id)
        REFERENCES public.chain_blocks (id, blockchain_id) ON DELETE RESTRICT;
ALTER TABLE public.evm_nonce_proof_retirements
    DROP CONSTRAINT fk_evm_nonce_proof_retirements_block,
    ADD CONSTRAINT fk_evm_nonce_proof_retirements_block FOREIGN KEY (block_id, blockchain_id)
        REFERENCES public.chain_blocks (id, blockchain_id) ON DELETE RESTRICT;

COMMIT;
