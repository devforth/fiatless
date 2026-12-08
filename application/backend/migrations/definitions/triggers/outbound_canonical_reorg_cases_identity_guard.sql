-- Rule: a reorg case is never deleted, keeps its evidence, moves only along its lifecycle, and resolves only on
--   complete compensation, or on its transaction's reappearance or proof it can land no more.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_outbound_canonical_reorg_case.
-- Without it: a payout a reorg took could be settled twice, or its case closed with its money unaccounted.
CREATE TRIGGER outbound_canonical_reorg_cases_identity_guard BEFORE DELETE OR UPDATE ON public.outbound_canonical_reorg_cases FOR EACH ROW EXECUTE FUNCTION public.protect_outbound_canonical_reorg_case();
COMMENT ON TRIGGER outbound_canonical_reorg_cases_identity_guard ON public.outbound_canonical_reorg_cases IS
    'Rule: a reorg case is never deleted, keeps its evidence, moves only along its lifecycle, and resolves only on '
    'complete compensation, or on its transaction''s reappearance or proof it can land no more. Mechanism: re-check'
    ' only: BEFORE DELETE or UPDATE row trigger running protect_outbound_canonical_reorg_case. Without it: a payout'
    ' a reorg took could be settled twice, or its case closed with its money unaccounted.';
