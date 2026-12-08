-- Rule: a treasury count is evidence: it never changes, sits above the pin, and is the adjustment that credits its
--   gap.
-- Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running validate_treasury_count.
-- Without it: a custody gap could be counted twice, or its count rewritten.
CREATE TRIGGER treasury_counts_guard BEFORE INSERT OR DELETE OR UPDATE ON public.treasury_counts FOR EACH ROW EXECUTE FUNCTION public.validate_treasury_count();
COMMENT ON TRIGGER treasury_counts_guard ON public.treasury_counts IS
    'Rule: a treasury count is evidence: it never changes, sits above the pin, and is the adjustment that credits '
    'its gap. Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running '
    'validate_treasury_count. Without it: a custody gap could be counted twice, or its count rewritten.';
