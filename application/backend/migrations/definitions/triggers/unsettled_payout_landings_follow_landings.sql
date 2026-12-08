-- Rule: unsettled_payout_landings is written only by the statements whose history it keeps.
-- Mechanism: reject: BEFORE INSERT or DELETE or UPDATE row trigger running reject_direct_kept_row_write.
-- Without it: a hand edit could make a kept list disagree with its source rows.
CREATE TRIGGER unsettled_payout_landings_follow_landings BEFORE INSERT OR DELETE OR UPDATE ON public.unsettled_payout_landings FOR EACH ROW EXECUTE FUNCTION public.reject_direct_kept_row_write();
COMMENT ON TRIGGER unsettled_payout_landings_follow_landings ON public.unsettled_payout_landings IS
    'Rule: unsettled_payout_landings is written only by the statements whose history it keeps. Mechanism: reject: '
    'BEFORE INSERT or DELETE or UPDATE row trigger running reject_direct_kept_row_write. Without it: a hand edit '
    'could make a kept list disagree with its source rows.';
