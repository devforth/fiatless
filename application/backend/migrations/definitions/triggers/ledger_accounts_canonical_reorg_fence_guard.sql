-- Rule: an account an unresolved reorg case owns stays frozen, and a reorg freeze has an owning case.
-- Mechanism: re-check only: AFTER INSERT or UPDATE row trigger, deferred to commit, running
--   validate_outbound_canonical_reorg_account_state.
-- Without it: an account a reorg is compensating could be spent from, or frozen forever.
CREATE CONSTRAINT TRIGGER ledger_accounts_canonical_reorg_fence_guard AFTER INSERT OR UPDATE ON public.ledger_accounts DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_outbound_canonical_reorg_account_state();
COMMENT ON TRIGGER ledger_accounts_canonical_reorg_fence_guard ON public.ledger_accounts IS
    'Rule: an account an unresolved reorg case owns stays frozen, and a reorg freeze has an owning case. Mechanism:'
    ' re-check only: AFTER INSERT or UPDATE row trigger, deferred to commit, running '
    'validate_outbound_canonical_reorg_account_state. Without it: an account a reorg is compensating could be spent'
    ' from, or frozen forever.';
