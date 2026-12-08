-- Rule: a payout hold is released for coins spent elsewhere only once a confirmed transaction that is none of its
--   versions spent one of its coins and none paid its destination.
-- Mechanism: reject: BEFORE UPDATE row trigger, when ((((old.status)::text = 'active'::text) AND
--   ((new.status)::text = 'released'::text) AND ((new.release_reason_code)::text =
--   'coins_spent_elsewhere'::text))), running reject_unproven_coins_spent_elsewhere_release.
-- Without it: a payout could be paid again while its own transaction holds its coins.
CREATE TRIGGER withdrawal_reservations_coins_spent_elsewhere_guard BEFORE UPDATE ON public.withdrawal_reservations FOR EACH ROW WHEN ((((old.status)::text = 'active'::text) AND ((new.status)::text = 'released'::text) AND ((new.release_reason_code)::text = 'coins_spent_elsewhere'::text))) EXECUTE FUNCTION public.reject_unproven_coins_spent_elsewhere_release();
COMMENT ON TRIGGER withdrawal_reservations_coins_spent_elsewhere_guard ON public.withdrawal_reservations IS
    'Rule: a payout hold is released for coins spent elsewhere only once a confirmed transaction that is none of '
    'its versions spent one of its coins and none paid its destination. Mechanism: reject: BEFORE UPDATE row '
    'trigger, when ((((old.status)::text = ''active''::text) AND ((new.status)::text = ''released''::text) AND '
    '((new.release_reason_code)::text = ''coins_spent_elsewhere''::text))), running '
    'reject_unproven_coins_spent_elsewhere_release. Without it: a payout could be paid again while its own '
    'transaction holds its coins.';
