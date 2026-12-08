-- Rule: a reorg account fence belongs to an unresolved case, fences its frozen account, and owns that case's payout
--   hold.
-- Mechanism: row lock: BEFORE INSERT row trigger running validate_new_outbound_canonical_reorg_account_fence.
-- Without it: a case could claim money it never spent, or leave its account unfenced.
CREATE TRIGGER outbound_canonical_reorg_account_fences_insert_guard BEFORE INSERT ON public.outbound_canonical_reorg_account_fences FOR EACH ROW EXECUTE FUNCTION public.validate_new_outbound_canonical_reorg_account_fence();
COMMENT ON TRIGGER outbound_canonical_reorg_account_fences_insert_guard ON public.outbound_canonical_reorg_account_fences IS
    'Rule: a reorg account fence belongs to an unresolved case, fences its frozen account, and owns that case''s '
    'payout hold. Mechanism: row lock: BEFORE INSERT row trigger running '
    'validate_new_outbound_canonical_reorg_account_fence. Without it: a case could claim money it never spent, or '
    'leave its account unfenced.';
