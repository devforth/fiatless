-- Rule: a payout hold is released as paid by another transaction only once the payout is confirmed on the confirmed
--   transaction that spent its coins and paid its destination.
-- Mechanism: reject: BEFORE UPDATE row trigger, when ((((old.status)::text = 'active'::text) AND
--   ((new.status)::text = 'released'::text) AND ((new.release_reason_code)::text =
--   'paid_by_another_transaction'::text))), running reject_unproven_paid_elsewhere_release.
-- Without it: a payout's hold could be released while nothing paid it.
CREATE TRIGGER withdrawal_reservations_paid_by_another_transaction_guard BEFORE UPDATE ON public.withdrawal_reservations FOR EACH ROW WHEN ((((old.status)::text = 'active'::text) AND ((new.status)::text = 'released'::text) AND ((new.release_reason_code)::text = 'paid_by_another_transaction'::text))) EXECUTE FUNCTION public.reject_unproven_paid_elsewhere_release();
COMMENT ON TRIGGER withdrawal_reservations_paid_by_another_transaction_guard ON public.withdrawal_reservations IS
    'Rule: a payout hold is released as paid by another transaction only once the payout is confirmed on the '
    'confirmed transaction that spent its coins and paid its destination. Mechanism: reject: BEFORE UPDATE row '
    'trigger, when ((((old.status)::text = ''active''::text) AND ((new.status)::text = ''released''::text) AND '
    '((new.release_reason_code)::text = ''paid_by_another_transaction''::text))), running '
    'reject_unproven_paid_elsewhere_release. Without it: a payout''s hold could be released while nothing paid it.';
