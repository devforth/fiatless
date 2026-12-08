-- Rule: a block stops being canonical only once no confirming or confirmed transaction it includes is left.
-- Mechanism: re-check only: AFTER UPDATE row trigger, deferred to commit, running
--   validate_chain_block_confirmation_links.
-- Without it: a confirmed transaction could point at a block a reorg took.
CREATE CONSTRAINT TRIGGER chain_blocks_confirmation_links_guard AFTER UPDATE ON public.chain_blocks DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_chain_block_confirmation_links();
COMMENT ON TRIGGER chain_blocks_confirmation_links_guard ON public.chain_blocks IS
    'Rule: a block stops being canonical only once no confirming or confirmed transaction it includes is left. '
    'Mechanism: re-check only: AFTER UPDATE row trigger, deferred to commit, running '
    'validate_chain_block_confirmation_links. Without it: a confirmed transaction could point at a block a reorg '
    'took.';
