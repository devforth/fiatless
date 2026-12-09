-- Rule: a block stops being canonical only once no confirming or confirmed transaction it includes is left.
-- Mechanism: re-check only, deferred to commit.
-- Without it: a confirmed transaction could point at a block a reorg took.
CREATE OR REPLACE FUNCTION public.validate_chain_block_confirmation_links() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF EXISTS (
        SELECT 1
          FROM public.chain_transactions transaction_snapshot
         WHERE transaction_snapshot.inclusion_block_id = NEW.id
           AND transaction_snapshot.blockchain_id = NEW.blockchain_id
           AND transaction_snapshot.state IN ('confirming', 'confirmed')
           AND (
               NEW.status <> 'canonical' OR
               transaction_snapshot.inclusion_position IS DISTINCT FROM NEW.position OR
               transaction_snapshot.inclusion_block_hash IS DISTINCT FROM NEW.block_hash
           )
    ) THEN
        RAISE EXCEPTION 'canonical inclusion block still has confirming or confirmed transactions'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_chain_block_confirmation_links() IS
    'Rule: a block stops being canonical only once no confirming or confirmed transaction it includes is left. '
    'Mechanism: re-check only, deferred to commit. Without it: a confirmed transaction could point at a block a '
    'reorg took.';

REVOKE ALL ON FUNCTION public.validate_chain_block_confirmation_links() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_chain_block_confirmation_links() TO fiatless_runtime;

-- Rule: a block stops being canonical only once no confirming or confirmed transaction it includes is left.
-- Mechanism: re-check only: AFTER UPDATE row trigger, deferred to commit, running
--   validate_chain_block_confirmation_links.
-- Without it: a confirmed transaction could point at a block a reorg took.
DROP TRIGGER IF EXISTS chain_blocks_confirmation_links_guard ON public.chain_blocks;
CREATE CONSTRAINT TRIGGER chain_blocks_confirmation_links_guard AFTER UPDATE ON public.chain_blocks DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_chain_block_confirmation_links();
COMMENT ON TRIGGER chain_blocks_confirmation_links_guard ON public.chain_blocks IS
    'Rule: a block stops being canonical only once no confirming or confirmed transaction it includes is left. '
    'Mechanism: re-check only: AFTER UPDATE row trigger, deferred to commit, running '
    'validate_chain_block_confirmation_links. Without it: a confirmed transaction could point at a block a reorg '
    'took.';
