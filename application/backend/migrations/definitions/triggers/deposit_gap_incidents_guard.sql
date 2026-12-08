-- Rule: a deposit gap incident opens open, keeps its wallet, asset and kind, is credited by the adjustment that
--   credits it as last compared, is superseded only by that credit's reversal, and is never deleted.
-- Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running guard_deposit_gap_incident.
-- Without it: a gap could be credited twice, or its evidence lost.
CREATE TRIGGER deposit_gap_incidents_guard BEFORE INSERT OR DELETE OR UPDATE ON public.deposit_gap_incidents FOR EACH ROW EXECUTE FUNCTION public.guard_deposit_gap_incident();
COMMENT ON TRIGGER deposit_gap_incidents_guard ON public.deposit_gap_incidents IS
    'Rule: a deposit gap incident opens open, keeps its wallet, asset and kind, is credited by the adjustment that '
    'credits it as last compared, is superseded only by that credit''s reversal, and is never deleted. Mechanism: '
    're-check only: BEFORE INSERT or DELETE or UPDATE row trigger running guard_deposit_gap_incident. Without it: a'
    ' gap could be credited twice, or its evidence lost.';
