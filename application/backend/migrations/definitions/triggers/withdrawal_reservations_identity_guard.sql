-- Rule: a payout hold is never deleted, keeps its identity and amount, moves only along its lifecycle, is consumed
--   only by its matching settlement debit within the held amount, and is released for a consumed nonce only once
--   the nonce is proven taken.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_withdrawal_reservation.
-- Without it: a hold could be released while its payout can still spend it, so the money is spent twice.
CREATE TRIGGER withdrawal_reservations_identity_guard BEFORE DELETE OR UPDATE ON public.withdrawal_reservations FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_reservation();
COMMENT ON TRIGGER withdrawal_reservations_identity_guard ON public.withdrawal_reservations IS
    'Rule: a payout hold is never deleted, keeps its identity and amount, moves only along its lifecycle, is '
    'consumed only by its matching settlement debit within the held amount, and is released for a consumed nonce '
    'only once the nonce is proven taken. Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running '
    'protect_withdrawal_reservation. Without it: a hold could be released while its payout can still spend it, so '
    'the money is spent twice.';
