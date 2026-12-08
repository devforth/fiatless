-- Rule: a payout hold is taken only while its network's canonical checkpoint admits a spend: missing, ambiguous,
--   stale, halted, failing or lagging checkpoints admit none.
-- Mechanism: row lock: BEFORE INSERT row trigger running validate_healthy_canonical_checkpoint_for_reservation.
-- Without it: money could leave while the scanner is blind to a reorg or a double spend.
CREATE TRIGGER withdrawal_reservations_canonical_checkpoint_guard BEFORE INSERT ON public.withdrawal_reservations FOR EACH ROW EXECUTE FUNCTION public.validate_healthy_canonical_checkpoint_for_reservation();
COMMENT ON TRIGGER withdrawal_reservations_canonical_checkpoint_guard ON public.withdrawal_reservations IS
    'Rule: a payout hold is taken only while its network''s canonical checkpoint admits a spend: missing, '
    'ambiguous, stale, halted, failing or lagging checkpoints admit none. Mechanism: row lock: BEFORE INSERT row '
    'trigger running validate_healthy_canonical_checkpoint_for_reservation. Without it: money could leave while the'
    ' scanner is blind to a reorg or a double spend.';
