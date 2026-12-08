-- Rule: an unresolved reorg case keeps its signed intent and fences every account its holds use, and a resolved one
--   thaws only the accounts it alone froze.
-- Mechanism: re-check only: AFTER INSERT or UPDATE row trigger, deferred to commit, running
--   validate_outbound_canonical_reorg_case_fences.
-- Without it: a reorg's accounts could be spent while it is open, or stay frozen after it closes.
CREATE CONSTRAINT TRIGGER outbound_canonical_reorg_cases_fence_guard AFTER INSERT OR UPDATE ON public.outbound_canonical_reorg_cases DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_outbound_canonical_reorg_case_fences();
COMMENT ON TRIGGER outbound_canonical_reorg_cases_fence_guard ON public.outbound_canonical_reorg_cases IS
    'Rule: an unresolved reorg case keeps its signed intent and fences every account its holds use, and a resolved '
    'one thaws only the accounts it alone froze. Mechanism: re-check only: AFTER INSERT or UPDATE row trigger, '
    'deferred to commit, running validate_outbound_canonical_reorg_case_fences. Without it: a reorg''s accounts '
    'could be spent while it is open, or stay frozen after it closes.';
