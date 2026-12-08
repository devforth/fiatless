-- Rule: a payout hold opens active, by the payout's live signing claim, on its active ledger account, the exact
--   principal or the native fee (a sweep holds no principal), within the confirmed balance.
-- Mechanism: row lock: BEFORE INSERT row trigger running validate_new_withdrawal_reservation.
-- Without it: a payout could spend money the ledger does not hold, or two holds overdraw one account.
CREATE TRIGGER withdrawal_reservations_insert_guard BEFORE INSERT ON public.withdrawal_reservations FOR EACH ROW EXECUTE FUNCTION public.validate_new_withdrawal_reservation();
COMMENT ON TRIGGER withdrawal_reservations_insert_guard ON public.withdrawal_reservations IS
    'Rule: a payout hold opens active, by the payout''s live signing claim, on its active ledger account, the exact'
    ' principal or the native fee (a sweep holds no principal), within the confirmed balance. Mechanism: row lock: '
    'BEFORE INSERT row trigger running validate_new_withdrawal_reservation. Without it: a payout could spend money '
    'the ledger does not hold, or two holds overdraw one account.';
