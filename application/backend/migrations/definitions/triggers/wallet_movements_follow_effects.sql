-- Rule: wallet_movements is written only by the statements whose history it keeps.
-- Mechanism: reject: BEFORE INSERT or DELETE or UPDATE row trigger running reject_direct_kept_row_write.
-- Without it: a hand edit could make a kept list disagree with its source rows.
CREATE TRIGGER wallet_movements_follow_effects BEFORE INSERT OR DELETE OR UPDATE ON public.wallet_movements FOR EACH ROW EXECUTE FUNCTION public.reject_direct_kept_row_write();
COMMENT ON TRIGGER wallet_movements_follow_effects ON public.wallet_movements IS
    'Rule: wallet_movements is written only by the statements whose history it keeps. Mechanism: reject: BEFORE '
    'INSERT or DELETE or UPDATE row trigger running reject_direct_kept_row_write. Without it: a hand edit could '
    'make a kept list disagree with its source rows.';
