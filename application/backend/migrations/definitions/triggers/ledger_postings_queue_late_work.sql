-- Rule: a new posting queues the customer address it moved, root chain effect first, for the late pass.
-- Mechanism: kept total: AFTER INSERT statement trigger running queue_late_work_of_postings.
-- Without it: work that waits on an address's postings would never run.
CREATE TRIGGER ledger_postings_queue_late_work AFTER INSERT ON public.ledger_postings REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_postings();
COMMENT ON TRIGGER ledger_postings_queue_late_work ON public.ledger_postings IS
    'Rule: a new posting queues the customer address it moved, root chain effect first, for the late pass. '
    'Mechanism: kept total: AFTER INSERT statement trigger running queue_late_work_of_postings. Without it: work '
    'that waits on an address''s postings would never run.';
